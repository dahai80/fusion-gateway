//go:build !darwin

package media

import (
	"fmt"
	"unsafe"
)

// loadLibrary is a stub on non-darwin platforms: the fusion-shm media
// plane is macOS-only (osagent-optim-1226.md §4).
func loadLibrary(path string) error {
	return fmt.Errorf("fusion-shm media plane is macOS-only")
}

// Non-darwin fshm* stubs: Manager.Start gates every ABI call behind
// loadLibrary (which always fails here), so these only exist to keep the
// CGO_ENABLED=0 linux/windows cross-compiles building. Each returns the
// zero value so an accidental direct call fails the ABI contract (nil
// pointer / zero code) instead of panicking on a nil func.
var (
	fshmVersion           func() uint32 = func() uint32 { return 0 }
	fshmRingCreate        func(slots uint32, stride uint32) unsafe.Pointer = func(uint32, uint32) unsafe.Pointer { return nil }
	fshmRingAttach        func(fd int32) unsafe.Pointer                    = func(int32) unsafe.Pointer { return nil }
	fshmRingFree          func(ring unsafe.Pointer)                        = func(unsafe.Pointer) {}
	fshmRingFd            func(ring unsafe.Pointer) int32                  = func(unsafe.Pointer) int32 { return -1 }
	fshmPublish           func(ring unsafe.Pointer, data unsafe.Pointer, length uint32, epoch uint64, nowMs uint64, ttlMs uint64, outSlot *uint32, outGeneration *uint64) int32 = func(unsafe.Pointer, unsafe.Pointer, uint32, uint64, uint64, uint64, *uint32, *uint64) int32 { return 4 }
	fshmAcquire           func(ring unsafe.Pointer, slot uint32, generation uint64, worker uint32) int32       = func(unsafe.Pointer, uint32, uint64, uint32) int32 { return 4 }
	fshmRead              func(ring unsafe.Pointer, slot uint32, generation uint64, buf unsafe.Pointer, cap uint32, outLen *uint32) int32 = func(unsafe.Pointer, uint32, uint64, unsafe.Pointer, uint32, *uint32) int32 { return 4 }
	fshmRelease           func(ring unsafe.Pointer, slot uint32, generation uint64, worker uint32) int32  = func(unsafe.Pointer, uint32, uint64, uint32) int32 { return 4 }
	fshmAdvanceEpoch      func(ring unsafe.Pointer, epoch uint64)                                         = func(unsafe.Pointer, uint64) {}
	fshmReclaimDeadWorker func(ring unsafe.Pointer, worker uint32)                                        = func(unsafe.Pointer, uint32) {}
)
