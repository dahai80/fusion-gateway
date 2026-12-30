#!/bin/sh
# Cross-compile fusion-gateway for HarmonyOS (鸿蒙 NEXT) devices.
#
# HarmonyOS NEXT devices run a Linux kernel with a musl-like userspace and
# mksh/toybox shell. Go has no official GOOS=ohos target, but the gateway is
# a pure-Go (CGO_ENABLED=0) static binary, so the standard GOOS=linux build
# runs on the device unchanged — same path as the Docker/CI linux artifacts.
#
# Usage:
#   sh scripts/build-ohos.sh              # default ARCH=arm64 (most devices)
#   ARCH=amd64 sh scripts/build-ohos.sh   # x86_64 emulator / devboard
#
# Output: dist/ohos/gateway-linux-<ARCH> (+ sha256)

set -eu

cd "$(dirname "$0")/.."

ARCH="${ARCH:-arm64}"
case "$ARCH" in
    arm64|arm|amd64) ;;
    *) echo "ERROR: unsupported ARCH='$ARCH' (arm64|arm|amd64)" >&2; exit 1 ;;
esac

OUT_DIR="dist/ohos"
OUT_BIN="$OUT_DIR/gateway-linux-$ARCH"

mkdir -p "$OUT_DIR"

CGO_ENABLED=0 GOOS=linux GOARCH="$ARCH" go build \
    -tags "netgo osusergo" \
    -trimpath \
    -ldflags="-s -w" \
    -o "$OUT_BIN" \
    ./cmd/gateway

SIZE=$(du -h "$OUT_BIN" | cut -f1)
SHA=$(sha256sum "$OUT_BIN" 2>/dev/null | cut -d' ' -f1 || shasum -a 256 "$OUT_BIN" | cut -d' ' -f1)

echo "Built $OUT_BIN ($SIZE)"
echo "sha256: $SHA"
