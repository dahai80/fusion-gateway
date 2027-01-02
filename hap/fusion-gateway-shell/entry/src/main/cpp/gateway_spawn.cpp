#include "napi/native_api.h"
#include <atomic>
#include <cerrno>
#include <cstring>
#include <dlfcn.h>
#include <fcntl.h>
#include <pthread.h>
#include <signal.h>
#include <string>
#include <unistd.h>

static const char *TAG = "gateway_spawn";

static std::string GetStringArg(napi_env env, napi_value value) {
    size_t size = 0;
    napi_get_value_string_utf8(env, value, nullptr, 0, &size);
    std::string result(size, '\0');
    napi_get_value_string_utf8(env, value, &result[0], size + 1, &size);
    return result;
}

// Mirrors the cgo typedefs in cmd/gateway/ohos_child.go and the AbilityKit
// NativeChildProcess_Args layout.
typedef struct ohos_ncp_fd {
    char *name;
    int fd;
    struct ohos_ncp_fd *next;
} ohos_ncp_fd;

typedef struct {
    ohos_ncp_fd *head;
} ohos_ncp_fdlist;

typedef struct {
    char *entryParams;
    ohos_ncp_fdlist fdList;
} ohos_ncp_args;

typedef int (*ohos_main_fn)(ohos_ncp_args *);

static std::atomic<bool> g_running{false};
static std::atomic<int> g_exit_code{0};

struct MainThreadCtx {
    ohos_main_fn main;
    ohos_ncp_args *args;
};

// Redirect fd 2 into <home>/gateway.stderr.log so Go runtime fatal errors,
// panics and slog output are inspectable: the app sandbox sends stderr to
// /dev/null, which made any Go-side startup failure invisible.
static void RedirectStderr(const std::string &entryParams) {
    std::string home;
    const std::string key = "\"home\":\"";
    size_t pos = entryParams.find(key);
    if (pos == std::string::npos) {
        return;
    }
    size_t start = pos + key.size();
    size_t end = entryParams.find('"', start);
    if (end == std::string::npos || end == start) {
        return;
    }
    home = entryParams.substr(start, end - start);

    std::string logPath = home + "/gateway.stderr.log";
    int fd = open(logPath.c_str(), O_WRONLY | O_CREAT | O_APPEND, 0644);
    if (fd < 0) {
        return;
    }
    dup2(fd, 2);
    if (fd != 2) {
        close(fd);
    }
}

static void *MainThreadBody(void *raw) {
    MainThreadCtx *ctx = static_cast<MainThreadCtx *>(raw);
    g_running = true;
    RedirectStderr(ctx->args->entryParams ? ctx->args->entryParams : "");
    g_exit_code = ctx->main(ctx->args);
    g_running = false;
    free(ctx->args->entryParams);
    free(ctx->args);
    delete ctx;
    return nullptr;
}

// dlopen the Go c-shared libgateway.so and call Main on a detached pthread.
// The gateway runs INSIDE the app process: SELinux denies execv of any
// app-shipped binary and startNativeChildProcess returns 801 on phones, but
// dlopen of the app's own native libs is the sanctioned path. Go's
// signal.Notify intercepts SIGTERM, so stopGateway (kill to self) shuts the
// gateway down gracefully without killing the app.
static napi_value StartGatewayInProcess(napi_env env, napi_callback_info info) {
    size_t argc = 2;
    napi_value argv[2];
    napi_get_cb_info(env, info, &argc, argv, nullptr, nullptr);

    std::string libPath = GetStringArg(env, argv[0]);
    std::string entryParams = GetStringArg(env, argv[1]);

    if (g_running.load()) {
        napi_throw_error(env, nullptr, "gateway already running in-process");
        return nullptr;
    }

    void *handle = nullptr;
    if (!libPath.empty()) {
        handle = dlopen(libPath.c_str(), RTLD_NOW | RTLD_LOCAL);
    }
    if (handle == nullptr) {
        const char *pathErr = dlerror();
        handle = dlopen("libgateway.so", RTLD_NOW | RTLD_LOCAL);
        if (handle == nullptr) {
            std::string msg = std::string("dlopen failed: path=") +
                (pathErr ? pathErr : "?") + " soname=" + dlerror();
            napi_throw_error(env, nullptr, msg.c_str());
            return nullptr;
        }
    }

    void *sym = dlsym(handle, "Main");
    if (sym == nullptr) {
        napi_throw_error(env, nullptr, (std::string("dlsym Main failed: ") + dlerror()).c_str());
        return nullptr;
    }

    ohos_ncp_args *args = static_cast<ohos_ncp_args *>(calloc(1, sizeof(ohos_ncp_args)));
    if (args == nullptr) {
        napi_throw_error(env, nullptr, "calloc ohos_ncp_args failed");
        return nullptr;
    }
    args->entryParams = strdup(entryParams.c_str());

    MainThreadCtx *ctx = new MainThreadCtx{reinterpret_cast<ohos_main_fn>(sym), args};

    pthread_t tid;
    pthread_attr_t attr;
    pthread_attr_init(&attr);
    pthread_attr_setdetachstate(&attr, PTHREAD_CREATE_DETACHED);
    pthread_attr_setstacksize(&attr, 8 * 1024 * 1024);
    int rc = pthread_create(&tid, &attr, MainThreadBody, ctx);
    pthread_attr_destroy(&attr);
    if (rc != 0) {
        free(args->entryParams);
        free(args);
        delete ctx;
        napi_throw_error(env, nullptr, (std::string("pthread_create failed: ") + strerror(rc)).c_str());
        return nullptr;
    }

    napi_value out;
    napi_create_int64(env, static_cast<int64_t>(getpid()), &out);
    return out;
}

// SIGTERM to SELF: the Go runtime inside this process has signal.Notify
// registered and performs the graceful shutdown.
static napi_value StopGateway(napi_env env, napi_callback_info info) {
    kill(getpid(), SIGTERM);
    napi_value out;
    napi_get_boolean(env, true, &out);
    return out;
}

static napi_value IsRunning(napi_env env, napi_callback_info info) {
    napi_value out;
    napi_get_boolean(env, g_running.load(), &out);
    return out;
}

static napi_value ExitCode(napi_env env, napi_callback_info info) {
    napi_value out;
    napi_create_int64(env, g_exit_code.load(), &out);
    return out;
}

EXTERN_C_START
static napi_value Init(napi_env env, napi_value exports) {
    napi_property_descriptor desc[] = {
        {"startGatewayInProcess", nullptr, StartGatewayInProcess, nullptr, nullptr, nullptr, napi_default, nullptr},
        {"stopGateway", nullptr, StopGateway, nullptr, nullptr, nullptr, napi_default, nullptr},
        {"isRunning", nullptr, IsRunning, nullptr, nullptr, nullptr, napi_default, nullptr},
        {"exitCode", nullptr, ExitCode, nullptr, nullptr, nullptr, napi_default, nullptr},
    };
    napi_define_properties(env, exports, sizeof(desc) / sizeof(desc[0]), desc);
    return exports;
}
EXTERN_C_END

static napi_module gatewaySpawnModule = {
    .nm_version = 1,
    .nm_flags = 0,
    .nm_filename = nullptr,
    .nm_register_func = Init,
    .nm_modname = "gateway_spawn",
    .nm_priv = nullptr,
    .reserved = {0},
};

extern "C" __attribute__((constructor)) void RegisterGatewaySpawnModule(void) {
    napi_module_register(&gatewaySpawnModule);
}
