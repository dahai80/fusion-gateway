#!/bin/sh
# Stage the payload for the HAP carrier shell.
#
# The gateway binary ships as a NATIVE LIBRARY (libs/arm64-v8a/libgateway.so):
# the app SELinux domain denies exec from its sandbox files/ dir (verified on
# SGT-AL10 / NEXT 6.0.0 — execv returns EACCES even with mode 0700), but it may
# exec files in the installed native lib dir. Only the config is extracted into
# files/ at runtime (it is the writable, hot-reloadable part).
#
# Usage: sh scripts/hap-stage.sh        (cross-compiles if payload missing)
set -eu

cd "$(dirname "$0")/.."

LIBS_DIR="hap/fusion-gateway-shell/entry/libs/arm64-v8a"
RAWFILE="hap/fusion-gateway-shell/entry/src/main/resources/rawfile"
# The gateway ships as a Go c-shared library: SELinux denies execv of any
# app-shipped binary and startNativeChildProcess returns 801 on phones, so
# libgateway_spawn.so dlopens this .so and runs Main inside the app process.
SO="dist/ohos/libgateway.so"

if [ ! -f "$SO" ]; then
    echo "payload missing, building c-shared libgateway.so..."
    # The musl bootstrap patch lives in a local patched Go toolchain
    # (.toolchain-ohos/, gitignored — 6 files captured in
    # scripts/ohos/_toolchain-patch/). A stock go binary builds a .so that
    # cppcrashes on-device; worse, without the ohos cross-env it silently
    # produces a Mach-O instead of an ELF. Prefer the patched toolchain.
    if [ -x ".toolchain-ohos/bin/go" ]; then
        GO_BIN="$(pwd)/.toolchain-ohos/bin/go"
    else
        GO_BIN="$(command -v go)"
        echo "WARNING: .toolchain-ohos/bin/go not found — using stock go; the" >&2
        echo "resulting .so will not boot on HarmonyOS (see docs/ohos.md)." >&2
    fi
    OHOS_CC=/Applications/DevEco-Studio.app/Contents/sdk/default/openharmony/native/llvm/bin/aarch64-unknown-linux-ohos-clang \
        CGO_ENABLED=1 GOOS=linux GOARCH=arm64 CC="$OHOS_CC" \
        "$GO_BIN" build -tags "ohos netgo osusergo" -buildmode=c-shared -trimpath \
        -ldflags="-s -w" -o "$SO" ./cmd/gateway
fi

mkdir -p "$LIBS_DIR" "$RAWFILE"
cp "$SO" "$LIBS_DIR/libgateway.so"
cp config.ohos.yaml "$RAWFILE/config.ohos.yaml"
# Older builds shipped the binary via rawfile — drop the stale copy so the
# HAP does not carry the payload twice.
rm -f "$RAWFILE/gateway"

echo "staged:"
ls -la "$LIBS_DIR" "$RAWFILE"
