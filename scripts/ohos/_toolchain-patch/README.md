---
doc_id: fusion-gateway/ohos-toolchain-patch
product: fusion-gateway
class: core
entry: developer
doc_type: guide
title: { zh: "鸿蒙 musl 构建的 Go 工具链补丁", en: "Go toolchain patch for HarmonyOS musl builds" }
audience: engineer
status: draft
version: 0.9.286
updated: 2026-12-30
owner: "@dahai"
source_of_truth:
  - docs/ohos.md
  - docs/ohos_CN.md
---

# Go 1.26.12 toolchain patch for HarmonyOS (musl) c-shared builds

This directory holds a byte-identical copy of the 6 files modified in the
patched Go toolchain (go1.26.12) used to build `libgateway.so` for
HarmonyOS NEXT. The full toolchain (~232 MB) lives on the build machine
only (`.toolchain-ohos/`, gitignored) — this copy is the durable record.

The `_` prefix keeps `go build ./...` from treating these as package
sources.

## Why

Building `./cmd/gateway` with `-buildmode=c-shared` for HarmonyOS musl
(`GOOS=linux GOARCH=arm64`, CGO against
`aarch64-unknown-linux-ohos-clang`) crashes at startup on-device. Root
cause chain, in three layers:

1. musl invokes `.init_array` constructors with ZERO arguments; Go's
   shared-library entry `_rt0_arm64_lib` expects glibc's `(argc, argv)` in
   R0/R1 and stores register garbage.
2. `runtime.sysargs` scans FORWARD past argv/envp for auxv, but in the
   appspawn process the real auxv sits BEFORE `environ` — the scan finds
   nothing and `schedinit` dies with `failed to get system page size`.
3. Even with synthetic argv, `argc=0` makes `pflag.init`
   (`NewFlagSet(os.Args[0], ...)`) panic before any exported entry point
   runs.

Additionally, `TLSBSS` emits initial-exec TLS relocations that musl's
dlopen rejects in shared libraries.

## The fix

- `runtime/asm_arm64.s` — `_rt0_arm64_lib` calls `x_cgo_ohos_lib_args`
  under `#ifdef GOOS_linux` (CBZ-guarded so non-ohos linux is unaffected).
- `runtime/cgo.go` — declares the `_cgo_ohos_lib_args` pointer var.
- `runtime/cgo/callbacks.go` — `//go:cgo_import_static` +
  `//go:linkname` plumbing for the helper symbol.
- `runtime/cgo/gcc_ohos.c` — the helper: builds a contiguous synthetic
  stack `[argv0="gateway"][NULL][environ][NULL][auxv pairs][AT_NULL]`,
  auxv filled via musl `getauxval()`, AT_PAGESZ fallback 4096, argc=1.
- `runtime/tls_arm64.h` — `#define TLSG_IS_VARIABLE` for `GOOS_linux`
  (variable-offset tls_g instead of TLSBSS; no initial-exec relocations).
- `runtime/tls_arm64.s` — places `tls_g` in musl's 16-byte
  GAP_ABOVE_TP above the thread pointer.

## Apply to a fresh Go 1.26.12 tree

1. Copy the 6 files over the corresponding paths under `src/`.
2. Rebuild the toolchain: `cd src && ./make.bash` (linux/arm64 target
   support is stock).
3. Build the payload with the patched binary (see `scripts/hap-stage.sh`
   for the exact env), then verify on-device with
   `sh scripts/ohos/hap-smoke.sh` — SMOKE PASS is the acceptance bar.
