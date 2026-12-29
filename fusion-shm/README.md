---
doc_id: fusion-gateway/fusion-shm-readme
product: fusion-gateway
class: core
entry: service
doc_type: guide
title: { zh: "fusion-shm 槽位竞技场环形缓冲", en: "fusion-shm slot-arena ring buffer" }
audience: engineer
status: draft
version: 0.1.0
updated: 2026-12-27
owner: "@dahai"
source_of_truth:
  - fusion-shm/README.md
---

# fusion-shm

Anonymous POSIX slot-arena ring buffer with seqlock tear protection
(fusion-gateway issue #953, source: `architecture/osagent-dual-1226.md` §4
and `architecture/osagent-optim-1226.md` §4).

## Layout

- One anonymous arena per gateway process: `shm_open("/fshm_<pid>_<seq>",
  O_CREAT|O_EXCL|O_RDWR, 0600)` + `ftruncate` + `mmap(MAP_SHARED)` +
  immediate `shm_unlink`. The fd is the only handle and is distributed
  exclusively via UDS `SCM_RIGHTS`; the kernel reclaims when every holder
  exits.
- Red lines: control words and slot descriptors are `#[repr(C, align(128))]`
  (anti false sharing); the RingHeader, descriptor table and every data slot
  are 16 KB aligned (macOS ARM64 page) so a future
  `MTLDevice.makeBuffer(bytesNoCopy:)` can wrap the data arena.
- Pools: video 32 x 8 MB (256 MB), audio 128 x 64 KB (8 MB).
- Control word: single `AtomicU64` — `generation(30b) | state(2b) |
  reader_mask(32b)` with ARM64 LDAR/STLR/CASAL semantics. Two-phase publish
  (CAS FREE→WRITING, copy, Release store READY); reader exit CAS-verifies
  the generation, never a blind bit-clear.
- Lease reclamation: epoch-priority (old-epoch reader-less slots first),
  hard TTL seizure bumps the generation so any stalled reader's seqlock
  tail-check fails and the frame is dropped (`ShmLeaseExpiredError`).
- SHA-256 tiering: full hash for < 4 MB ROI/audit frames, none on the 4K
  hot path (generation check only).

## Crates

- `core/` — `fusion-shm-core` rlib: layout, control word, ring ops, POSIX
  backend, SCM_RIGHTS send/recv.
- `py/` — `fusion-shm-py` cdylib (abi3-py311): `FusionShm` class with
  publish/read/reclaim_dead_worker/advance_epoch; copies run with the GIL
  released.

## CI gate G1 (osagent-optim-1226 §10.1)

`cargo test -p fusion-shm-core --lib` runs the gate: 1 writer + 4 readers x
2000 publishes with SHA-256 zero-tear assertion, hard-TTL seizure seqlock
interception, and SIGKILL-style orphan-bit cleanup. Runs on `macos-15`
ARM64 in CI as the `shm-gate` job.

## Status

- Shipped: core crate + PyO3 cdylib + G1 gate (this PR).
- Next: Go anchor integration in the gateway process — arena creation with
  worker registration and UDS SCM_RIGHTS distribution to osagent workers
  (opt-in config), per issue #953 "Blocking relationship" section.
