// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build linux

#include "libcgo.h"

#include <stdint.h>
#include <stdlib.h>

extern char **environ;
extern unsigned long getauxval(unsigned long);

/*
 * HarmonyOS NEXT ships musl as its C library. Unlike glibc (and Bionic),
 * musl invokes .init_array constructors with ZERO arguments, so the shared
 * library entry point _rt0_arm64_lib sees garbage in R0/R1 instead of
 * (argc, argv). Storing that garbage and later dereferencing it in
 * runtime.getGodebugEarly crashes the process before schedinit can run
 * sysargs.
 *
 * This helper rebuilds a complete synthetic process stack for the runtime.
 * Simply pointing argv at environ - 1 is NOT enough: Go locates auxv by
 * scanning forward past argv and envp (runtime.sysargs, os_linux.go), but in
 * the appspawn process the real auxv sits BEFORE environ on the original
 * stack, so a forward scan starting at environ only finds environ's own
 * terminator followed by unrelated memory. schedinit then fails with
 * "fatal error: failed to get system page size" because AT_PAGESZ is never
 * found.
 *
 * Layout built here (exactly what sysargs and goenvs_unix expect):
 *
 *   fake[0]          = "gateway"            argv[0] (argc = 1)
 *   fake[1]          = NULL                 argv terminator
 *   fake[2..envc+1]  = environ entries      envp strings (real environment)
 *   fake[envc+2]     = NULL                 envp terminator
 *   auxv pairs       = tag/value pairs      queried from musl getauxval()
 *   final pair       = AT_NULL, 0           auxv terminator
 *
 * argv[0] must be non-empty: package-init code (spf13/pflag) does
 * NewFlagSet(os.Args[0], ...) and panics "index out of range" on an
 * empty os.Args, which runs before our exported Main can fix anything.
 *
 * The block is contiguous, so sysargs' forward scan
 * (argv + (envc+2) * 8) lands exactly on the auxv pairs, and
 * goenvs_unix (argv+argc+1 walk) recovers the real environment.
 *
 * Called from _rt0_arm64_lib (runtime/asm_arm64.s) under #ifdef GOOS_linux
 * via the _cgo_ohos_lib_args pointer declared in callbacks.go.
 */

// AT_* constants (sys/auxv.h values; inlined to avoid header drift).
#define OHOS_AT_PHDR         3
#define OHOS_AT_PHENT        4
#define OHOS_AT_PHNUM        5
#define OHOS_AT_PAGESZ       6
#define OHOS_AT_BASE         7
#define OHOS_AT_ENTRY        9
#define OHOS_AT_UID          11
#define OHOS_AT_EUID         12
#define OHOS_AT_GID          13
#define OHOS_AT_EGID         14
#define OHOS_AT_HWCAP        16
#define OHOS_AT_CLKTCK       17
#define OHOS_AT_SECURE       23
#define OHOS_AT_RANDOM       25
#define OHOS_AT_HWCAP2       26
#define OHOS_AT_SYSINFO_EHDR 33

static char ohos_argv0[] = "gateway";

void
x_cgo_ohos_lib_args(int32_t *argc, char ***argv)
{
    static const unsigned long aux_tags[] = {
        OHOS_AT_PAGESZ,
        OHOS_AT_CLKTCK,
        OHOS_AT_HWCAP,
        OHOS_AT_HWCAP2,
        OHOS_AT_SECURE,
        OHOS_AT_RANDOM,
        OHOS_AT_UID,
        OHOS_AT_EUID,
        OHOS_AT_GID,
        OHOS_AT_EGID,
        OHOS_AT_PHDR,
        OHOS_AT_PHENT,
        OHOS_AT_PHNUM,
        OHOS_AT_BASE,
        OHOS_AT_ENTRY,
        OHOS_AT_SYSINFO_EHDR,
    };
    const int naux = (int)(sizeof(aux_tags) / sizeof(aux_tags[0]));
    int envc = 0;
    int i;
    int k;
    uintptr_t *block = NULL;
    char **fake = NULL;
    uintptr_t *auxv = NULL;

    if (environ != NULL) {
        while (environ[envc] != NULL) {
            envc++;
        }
    }

    // Slots: argv[0] + argv NULL + envc envp + envp NULL + 2*naux auxv
    // + AT_NULL pair.
    block = (uintptr_t *)malloc(
        (size_t)(2 + envc + 1 + 2 * naux + 2) * sizeof(uintptr_t));
    if (block == NULL) {
        // No recovery path — the runtime cannot start without argv. Fail
        // loudly (abort) instead of returning a broken pointer.
        abort();
    }

    fake = (char **)block;
    fake[0] = ohos_argv0;
    fake[1] = NULL;
    for (i = 0; i < envc; i++) {
        fake[2 + i] = environ[i];
    }
    fake[2 + envc] = NULL;

    auxv = block + 2 + envc + 1;
    for (k = 0; k < naux; k++) {
        auxv[2 * k] = aux_tags[k];
        auxv[2 * k + 1] = getauxval(aux_tags[k]);
    }
    // Guard against a missing AT_PAGESZ (getauxval returns 0 for absent
    // tags): physPageSize == 0 is a fatal runtime error. 4096 is the
    // minimum aarch64 kernel page size; the real value is normally present.
    if (auxv[1] == 0) {
        auxv[1] = 4096;
    }
    auxv[2 * naux] = 0;      // AT_NULL
    auxv[2 * naux + 1] = 0;

    *argc = 1;
    *argv = fake;
}
