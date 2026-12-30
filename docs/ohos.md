---
doc_id: fusion-gateway/ohos
product: fusion-gateway
class: core
entry: developer
doc_type: guide
title: { zh: "鸿蒙 (HarmonyOS NEXT) 运行指南", en: "Running on HarmonyOS NEXT" }
audience: engineer
status: draft
version: 0.9.286
updated: 2026-12-30
owner: "@dahai"
source_of_truth:
  - scripts/hap-stage.sh
  - scripts/ohos/hap-smoke.sh
  - config.ohos.yaml
---

# Running fusion-gateway on HarmonyOS (鸿蒙 NEXT)

fusion-gateway runs on HarmonyOS NEXT retail devices as a debug-signed HAP
carrier shell (`hap/fusion-gateway-shell`). The gateway itself ships as a Go
**c-shared library** (`libgateway.so`) that the app process dlopens and runs
in-process — it does not (and is not allowed to) exec an app-shipped binary;
see "Known limitations" for why.

## How it works

Go has no official `GOOS=ohos` target. HarmonyOS NEXT devices run a Linux
kernel, but their C library is **musl**, so the gateway is built with
`GOOS=linux GOARCH=arm64`, CGO enabled, linked against the HarmonyOS musl
cross-toolchain (a different path from the static linux artifacts used by
Docker/CI):

```bash
CGO_ENABLED=1 GOOS=linux GOARCH=arm64 \
    CC=<DevEco>/sdk/default/openharmony/native/llvm/bin/aarch64-unknown-linux-ohos-clang \
    go build -tags "ohos netgo osusergo" -buildmode=c-shared -trimpath \
    -ldflags="-s -w" -o dist/ohos/libgateway.so ./cmd/gateway
```

`scripts/hap-stage.sh` builds with exactly this environment and stages the
payload:

- `dist/ohos/libgateway.so` → `entry/libs/arm64-v8a/libgateway.so`
- `config.ohos.yaml` → `entry/src/main/resources/rawfile/config.ohos.yaml`

Runtime model (`cmd/gateway/ohos_child.go`,
`entry/src/main/cpp/gateway_spawn.cpp`):

1. ArkTS calls `startGatewayInProcess(libPath, entryParams)` exported by
   `libgateway_spawn.so`.
2. The native helper dlopens `libgateway.so` and runs its exported
   `Main(args *C.ohos_ncp_args)` on a detached pthread **inside the app
   process** (SELinux denies execv of app-shipped binaries and
   `startNativeChildProcess` returns 801 on phones — dlopen of the app's own
   native libs is the sanctioned path).
3. `Main` parses the `entryParams` JSON `{"config": <abs path>, "home":
   <filesDir>}`, chdirs to `home`, and boots the regular gateway runtime
   against the extracted `config.ohos.yaml`.
4. fd 2 is redirected to `<home>/gateway.stderr.log` so Go runtime fatals,
   panics and slog output are inspectable (the app sandbox sends stderr to
   /dev/null by default).
5. `stopGateway` sends SIGTERM to **self**; Go's `signal.Notify` intercepts
   it and performs the graceful shutdown without killing the app.

NAPI surface: `startGatewayInProcess` / `stopGateway` / `isRunning` /
`exitCode`.

## The musl bootstrap patch (toolchain)

Building a Go c-shared library for a musl system hits a fundamental
mismatch: **musl invokes `.init_array` constructors with ZERO arguments**,
while glibc/Bionic pass `(argc, argv)` to the shared-library entry
`_rt0_arm64_lib`. An unpatched Go runtime stores register garbage as
argc/argv. On a real device (SGT-AL10 / NEXT 6.0.0) this produced an actual
cppcrash; the problem peeled apart in three layers:

1. **Zero-argument constructors** → `_rt0_arm64_lib` treats garbage in R0/R1
   as argc/argv.
2. **auxv sits before environ** — Go's `runtime.sysargs` scans FORWARD past
   argv/envp for auxv, but in the appspawn process the real auxv on the
   original stack sits BEFORE `environ`; the forward scan finds nothing and
   `schedinit` dies with `fatal error: failed to get system page size`.
3. **Empty os.Args** — after synthesizing argv, `argc=0` makes
   `pflag.init`'s `NewFlagSet(os.Args[0], ...)` panic (`index out of range
   [0] with length 0`).

The fix is the C helper `x_cgo_ohos_lib_args` (in the patched toolchain's
`src/runtime/cgo/gcc_ohos.c`, called from `_rt0_arm64_lib` under
`#ifdef GOOS_linux`) which builds a contiguous synthetic process stack for
the runtime:

```
fake[0]         = "gateway"        argv[0] (argc = 1 — pflag needs non-empty os.Args)
fake[1]         = NULL             argv terminator
fake[2..envc+1] = environ entries  envp strings (real environment)
fake[envc+2]    = NULL             envp terminator
auxv pairs      = tag/value        queried via musl getauxval()
final pair      = AT_NULL, 0       auxv terminator
```

The block is contiguous, so sysargs' forward scan lands exactly on the auxv
pairs and `goenvs_unix` recovers the real environment. If musl's getauxval
cannot find AT_PAGESZ, it falls back to 4096.

A second musl constraint: TLSBSS emits initial-exec TLS relocations, which
musl's dlopen rejects in shared libraries ("initial-exec TLS resolves to
dynamic definition"). The patch therefore switches `GOOS_linux` arm64 to
the variable-offset `tls_g` scheme (`TLSG_IS_VARIABLE`), storing the offset
in musl's 16-byte GAP_ABOVE_TP — no TLS relocations, dlopen accepts the
library.

Patch reproduction: the full patched toolchain is ~232 MB (go1.26.12),
**kept on the local machine only, never committed** (`.toolchain-ohos/` is
gitignored). The 6 modified files are preserved byte-identical in-repo under
`scripts/ohos/_toolchain-patch/` (the `_` prefix keeps `go build ./...` from
treating them as package sources):

- `runtime/asm_arm64.s` — `_rt0_arm64_lib` calls the helper under
  `#ifdef GOOS_linux` with a CBZ guard
- `runtime/cgo.go`
- `runtime/cgo/callbacks.go` — declares `_cgo_ohos_lib_args`
- `runtime/cgo/gcc_ohos.c` — the helper itself
- `runtime/tls_arm64.h` — `TLSG_IS_VARIABLE` for `GOOS_linux`
- `runtime/tls_arm64.s` — tls_g data placement for musl GAP_ABOVE_TP

To apply: copy the 6 files over a clean Go 1.26.12 source tree, rebuild the
toolchain with linux/arm64 support, and rebuild `libgateway.so` via
`scripts/hap-stage.sh`. The acceptance bar is a passing smoke run
(`scripts/ohos/hap-smoke.sh`).

## Platform subsystems

| Subsystem | Status on HarmonyOS | How disabled |
|---|---|---|
| Route telemetry SHM (`internal/shm`, darwin shm_open / linux memfd) | off | `routing.telemetry.shm_enabled` is opt-in and defaults to false (`internal/config/config.go:354`); `config.ohos.yaml` omits it |
| Media / fusion-shm dylib (`internal/media`) | off | darwin-only dlopen, disabled by default |
| IOKit GPU metrics | off | `hardware.iokit.enabled: false` |
| gopsutil memory/CPU | off | no HarmonyOS port — `hardware.gopsutil.enabled: false` avoids an error every collect tick |
| Swap page-rate sampling | off | `hardware.swap.page_rate_sampling: false` (`/proc/vmstat` may be absent) |
| MLX metrics | off | no fusion-mlx engine on-device: `hardware.mlx_metrics.enabled: false` |
| flock / SO_REUSEPORT / signals | device-verified | generic `unix` build-tag paths; fallbacks exist (`reuseport_other.go`, `pressure_other.go`) |

## Build & install

Prerequisites: DevEco Studio with the OpenHarmony SDK (provides both the
`aarch64-unknown-linux-ohos-clang` cross-toolchain and `hdc`), Go 1.26+
patched as above.

```bash
sh scripts/hap-stage.sh
# then open hap/fusion-gateway-shell in DevEco Studio, generate a debug
# certificate/profile, and run hvigor assembleHap
```

Artifact:
`hap/fusion-gateway-shell/entry/build/default/outputs/default/entry-default-signed.hap`
(a debug-signed HAP installs fine on retail devices — the standard
development path).

## Smoke test

```bash
sh scripts/ohos/hap-smoke.sh
```

One command: installs the HAP (`hdc install -r`), launches
`com.fusion.gateway.harmonyos/EntryAbility`, forwards
`host tcp:11632 → device tcp:11432` (11632 is a registered one-shot
experiment port in `architecture/port-registry.yaml`; the host side
deliberately avoids 11432 so a local development gateway can never produce
a false-positive 200), and polls `/healthz` for up to 120s. **During that
window, tap "Start gateway" in the app.** On success it prints the healthz
body and `SMOKE PASS`; on failure it removes the port forward and prints
the app log paths (fail-visible).

On-device debug entry points: `hdc shell "hilog | grep GatewayManager"` and
the in-sandbox
`/data/app/el2/100/base/com.fusion.gateway.harmonyos/haps/entry/files/gateway.stderr.log`.

## Known limitations

- **SELinux exec policy (verified on SGT-AL10 / NEXT 6.0.0)**: the shell
  domain cannot exec binaries pushed to `/data/local/tmp`; the app sandbox
  cannot exec its own `files/` binaries either (execv returns EACCES even
  at mode 0700), and `startNativeChildProcess` returns 801 on phones. This
  is why the c-shared in-process model above is the only viable path; every
  retail-device bypass (`chcon`, `setenforce`, `hdc root`/`smode`,
  `/system/bin/hnp`) was verified closed.
- **Writable paths**: device sandboxes vary — `store.data_dir` and
  `observability.log_file` in `config.ohos.yaml` default to paths next to
  the deploy dir; adjust per device.
- **Auth**: `config.ohos.yaml` ships with `auth.enabled: false` so a bare
  device passes `/healthz`. Set `master_key` + `api_keys` before exposing
  beyond loopback (server.host binds `127.0.0.1` only; port 11432 is fixed
  in `architecture/port-registry.yaml` and must not change).
- **Hardware metrics**: memory/CPU/GPU signals are unavailable; the router
  operates without hardware-aware overload signals.
- **Lifecycle**: the gateway runs inside the app process — closing or
  force-killing the app terminates the gateway. For background survival,
  consider a long-running task lease.
