//go:build ohos

// In-process entry for the c-shared gateway library on HarmonyOS NEXT.
//
// The device SELinux policy denies execv of any app-shipped binary, and
// childProcessManager.startNativeChildProcess returns 801 on phones (only
// PCs/2-in-1/tablets allow it), so the gateway runs INSIDE the app process:
// libgateway_spawn.so dlopens libgateway.so and calls Main on a pthread.
// Go's signal.Notify inside run() intercepts SIGTERM, so stopGateway()
// (kill(SIGTERM, self)) still shuts the gateway down gracefully without
// killing the app.
//
// entryParams carries JSON {"config": <abs path>, "home": <filesDir>}; home
// becomes the cwd so store.data_dir ("./data") and log paths resolve inside
// the app sandbox. slog output goes to the process stderr (hilog).

package main

/*
typedef struct ohos_ncp_fd {
    char *name;
    int fd;
    struct ohos_ncp_fd *next;
} ohos_ncp_fd;

typedef struct {
    ohos_ncp_fd *head;
} ohos_ncp_fdlist;

// Mirrors AbilityKit NativeChildProcess_Args (entryParams + fdList) — the
// host passes this layout from gateway_spawn.cpp.
typedef struct {
    char *entryParams;
    ohos_ncp_fdlist fdList;
} ohos_ncp_args;
*/
import "C"

import (
    "encoding/json"
    "log/slog"
    "os"
)

type ohosEntryParams struct {
    Config string `json:"config"`
    Home   string `json:"home"`
}

//export Main
func Main(args *C.ohos_ncp_args) C.int {
    params := ohosEntryParams{}
    if args != nil && args.entryParams != nil {
        if err := json.Unmarshal([]byte(C.GoString(args.entryParams)), &params); err != nil {
            slog.Error("ohos gateway: bad entryParams", "error", err)
        }
    }
    if params.Home != "" {
        if err := os.Chdir(params.Home); err != nil {
            slog.Error("ohos gateway: chdir failed", "home", params.Home, "error", err)
        }
    }
    configPath := params.Config
    if configPath == "" {
        configPath = "config.ohos.yaml"
    }
    slog.Info("ohos gateway: starting in-process", "config", configPath, "pid", os.Getpid())
    if err := run(configPath); err != nil {
        slog.Error("ohos gateway: exited with error", "error", err)
        return 1
    }
    return 0
}
