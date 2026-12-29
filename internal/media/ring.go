package media

import (
	"errors"
	"fmt"
	"unsafe"
)

// C ABI result codes (include/fusion_shm.h).
const (
	codeOK      = 0
	codeInvalid = 1
	codeBusy    = 2
	codeExpired = 3
	codeIO      = 4
)

// Ring-level errors returned by the fusion-shm ABI.
var (
	ErrInvalid = errors.New("invalid argument or layout")
	ErrBusy    = errors.New("no free slot or lease already held")
	ErrExpired = errors.New("lease or epoch expired")
	ErrIO      = errors.New("shared memory syscall failed")
)

func errFromCode(code int32) error {
	switch code {
	case codeOK:
		return nil
	case codeInvalid:
		return ErrInvalid
	case codeBusy:
		return ErrBusy
	case codeExpired:
		return ErrExpired
	default:
		return fmt.Errorf("%w (code %d)", ErrIO, code)
	}
}

// Ring is a handle to one FSHM0001 shared-memory ring.
type Ring struct {
	ptr unsafe.Pointer
}

func createRing(slots, stride int) (*Ring, error) {
	ptr := fshmRingCreate(uint32(slots), uint32(stride))
	if ptr == nil {
		return nil, ErrInvalid
	}
	return &Ring{ptr: ptr}, nil
}

func attachRing(fd int) (*Ring, error) {
	ptr := fshmRingAttach(int32(fd))
	if ptr == nil {
		return nil, ErrInvalid
	}
	return &Ring{ptr: ptr}, nil
}

// Fd exposes the ring descriptor for SCM_RIGHTS distribution.
func (r *Ring) Fd() (int, error) {
	if r == nil || r.ptr == nil {
		return -1, ErrInvalid
	}
	fd := fshmRingFd(r.ptr)
	if fd < 0 {
		return -1, ErrInvalid
	}
	return int(fd), nil
}

// Close frees the ring handle.
func (r *Ring) Close() {
	if r == nil || r.ptr == nil {
		return
	}
	fshmRingFree(r.ptr)
	r.ptr = nil
}

// Publish copies data into a free slot and returns its (slot, generation) key.
func (r *Ring) Publish(data []byte, epoch, nowMs, ttlMs uint64) (uint32, uint64, error) {
	if r == nil || r.ptr == nil {
		return 0, 0, ErrInvalid
	}
	if uint64(len(data)) > 0xFFFFFFFF {
		return 0, 0, ErrInvalid
	}
	var src unsafe.Pointer
	if len(data) > 0 {
		src = unsafe.Pointer(&data[0])
	}
	var slot uint32
	var generation uint64
	code := fshmPublish(r.ptr, src, uint32(len(data)), epoch, nowMs, ttlMs, &slot, &generation)
	if code != codeOK {
		return 0, 0, errFromCode(code)
	}
	return slot, generation, nil
}

// Acquire sets this worker's lease bit on the slot.
func (r *Ring) Acquire(slot uint32, generation uint64, worker uint32) error {
	if r == nil || r.ptr == nil {
		return ErrInvalid
	}
	return errFromCode(fshmAcquire(r.ptr, slot, generation, worker))
}

// Read copies the slot payload into buf under a pin.
func (r *Ring) Read(slot uint32, generation uint64, buf []byte) (int, error) {
	if r == nil || r.ptr == nil {
		return 0, ErrInvalid
	}
	var dst unsafe.Pointer
	if len(buf) > 0 {
		dst = unsafe.Pointer(&buf[0])
	}
	var n uint32
	code := fshmRead(r.ptr, slot, generation, dst, uint32(len(buf)), &n)
	if code != codeOK {
		return 0, errFromCode(code)
	}
	return int(n), nil
}

// Release clears this worker's lease bit. False means the generation moved on.
func (r *Ring) Release(slot uint32, generation uint64, worker uint32) bool {
	if r == nil || r.ptr == nil {
		return false
	}
	return fshmRelease(r.ptr, slot, generation, worker) == 1
}

// AdvanceEpoch moves the active epoch forward (monotonic).
func (r *Ring) AdvanceEpoch(epoch uint64) {
	if r == nil || r.ptr == nil {
		return
	}
	fshmAdvanceEpoch(r.ptr, epoch)
}

// ReclaimDeadWorker clears every lease bit held by a dead worker.
func (r *Ring) ReclaimDeadWorker(worker uint32) {
	if r == nil || r.ptr == nil {
		return
	}
	fshmReclaimDeadWorker(r.ptr, worker)
}
