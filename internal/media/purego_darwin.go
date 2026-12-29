//go:build darwin

// Darwin binding: load the fusion-shm C ABI at runtime with purego so the
// gateway keeps building with CGO_ENABLED=0.
package media

import (
	"fmt"
	"unsafe"

	"github.com/ebitengine/purego"
)

var (
	fshmVersion           func() uint32
	fshmRingCreate        func(slots uint32, stride uint32) unsafe.Pointer
	fshmRingAttach        func(fd int32) unsafe.Pointer
	fshmRingFree          func(ring unsafe.Pointer)
	fshmRingFd            func(ring unsafe.Pointer) int32
	fshmPublish           func(ring unsafe.Pointer, data unsafe.Pointer, length uint32, epoch uint64, nowMs uint64, ttlMs uint64, outSlot *uint32, outGeneration *uint64) int32
	fshmAcquire           func(ring unsafe.Pointer, slot uint32, generation uint64, worker uint32) int32
	fshmRead              func(ring unsafe.Pointer, slot uint32, generation uint64, buf unsafe.Pointer, cap uint32, outLen *uint32) int32
	fshmRelease           func(ring unsafe.Pointer, slot uint32, generation uint64, worker uint32) int32
	fshmAdvanceEpoch      func(ring unsafe.Pointer, epoch uint64)
	fshmReclaimDeadWorker func(ring unsafe.Pointer, worker uint32)
)

// loadLibrary dlopens the fusion-shm dynamic library and binds the C ABI.
func loadLibrary(path string) error {
	if path == "" {
		return fmt.Errorf("library path empty (set FUSION_SHM_DYLIB)")
	}
	handle, err := purego.Dlopen(path, purego.RTLD_NOW|purego.RTLD_LOCAL)
	if err != nil {
		return err
	}
	purego.RegisterLibFunc(&fshmVersion, handle, "fshm_version")
	purego.RegisterLibFunc(&fshmRingCreate, handle, "fshm_ring_create")
	purego.RegisterLibFunc(&fshmRingAttach, handle, "fshm_ring_attach")
	purego.RegisterLibFunc(&fshmRingFree, handle, "fshm_ring_free")
	purego.RegisterLibFunc(&fshmRingFd, handle, "fshm_ring_fd")
	purego.RegisterLibFunc(&fshmPublish, handle, "fshm_publish")
	purego.RegisterLibFunc(&fshmAcquire, handle, "fshm_acquire")
	purego.RegisterLibFunc(&fshmRead, handle, "fshm_read")
	purego.RegisterLibFunc(&fshmRelease, handle, "fshm_release")
	purego.RegisterLibFunc(&fshmAdvanceEpoch, handle, "fshm_advance_epoch")
	purego.RegisterLibFunc(&fshmReclaimDeadWorker, handle, "fshm_reclaim_dead_worker")
	if got := fshmVersion(); got != 1 {
		return fmt.Errorf("unsupported fusion-shm ABI version %d", got)
	}
	return nil
}
