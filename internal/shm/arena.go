// Package shm implements the Go anchor side of fusion-shm (#953): the
// gateway is the anchor process that creates the anonymous slot-arena and
// distributes the fd to workers via UDS SCM_RIGHTS. The Rust crate
// (fusion-shm/core) is the reference implementation for the consumers;
// this file mirrors its binary layout exactly.
//
// Layout red lines (must match fusion-shm/core/src/layout.rs):
//   - RingHeader and SlotDescriptor are 128-byte aligned blocks
//   - descriptor table starts at 0x4000; data slots follow, 16 KB aligned
//   - control word: generation(30b) | state(2b) | reader_mask(32b)
package shm

import (
    "encoding/binary"
    "fmt"
    "log/slog"
    "os"
    "sync/atomic"
    "syscall"
    "unsafe"

    "golang.org/x/sys/unix"
)

const (
    Magic             = "FSHM0001"
    LayoutVersion     = 1
    PageSize          = 16 * 1024 // macOS ARM64 page
    DescriptorsOffset = 0x4000

    SlotFree    = 0
    SlotWriting = 1
    SlotReady   = 2

    MaxWorkers      = 32
    WorkerIDRemote  = 31

    headerSize = 128
    descSize   = 128
)

// RingGeometry mirrors fusion_shm::RingGeometry.
type RingGeometry struct {
    NumSlots  int
    SlotBytes int
}

func (g RingGeometry) roundUp(v, align int) int {
    return (v + align - 1) / align * align
}

func (g RingGeometry) SlotStride() int {
    return g.roundUp(g.SlotBytes, PageSize)
}

func (g RingGeometry) descriptorEnd() int {
    return DescriptorsOffset + g.NumSlots*descSize
}

func (g RingGeometry) SlotOffset(index int) int {
    return g.roundUp(g.descriptorEnd(), PageSize) + index*g.SlotStride()
}

func (g RingGeometry) TotalBytes() int {
    return g.roundUp(g.descriptorEnd(), PageSize) + g.NumSlots*g.SlotStride()
}

// Arena is one anonymous shared-memory region created by this process.
type Arena struct {
    fd      int
    base    []byte
    size    int
    name    string
    geoms   []RingGeometry
    offsets []int // ring i starts at offsets[i]
}

// Create makes the arena (shm_open O_CREAT|O_EXCL + ftruncate + mmap +
// immediate shm_unlink) and initializes every ring header. The permission
// bits are passed as c_uint (ARM64 varargs requirement).
func Create(seq uint64, leaseTTLMS uint64, geoms ...RingGeometry) (*Arena, error) {
    name := fmt.Sprintf("/fshm_%d_%d", os.Getpid(), seq)
    if len(name) > 31 {
        return nil, fmt.Errorf("shm name %q exceeds macOS 31-byte limit", name)
    }
    total := 0
    offsets := make([]int, 0, len(geoms))
    for _, g := range geoms {
        offsets = append(offsets, total)
        total += g.TotalBytes()
    }

    namePtr, err := unix.BytePtrFromString(name)
    if err != nil {
        return nil, err
    }
    fdRaw, _, errno := unix.Syscall(unix.SYS_SHM_OPEN, uintptr(unsafe.Pointer(namePtr)),
        uintptr(unix.O_CREAT|unix.O_EXCL|unix.O_RDWR), uintptr(0o600))
    fd := int(fdRaw)
    if errno != 0 {
        return nil, fmt.Errorf("shm_open %s: %w", name, errno)
    }
    unlinkPtr, _ := unix.BytePtrFromString(name)
    if _, _, e2 := unix.Syscall(unix.SYS_SHM_UNLINK, uintptr(unsafe.Pointer(unlinkPtr)), 0, 0); e2 != 0 {
        // Name may linger; the fd still works and close() reclaims.
        slog.Warn("shm_unlink failed", "name", name, "error", e2.Error())
    }
    if err := syscall.Ftruncate(fd, int64(total)); err != nil {
        unix.Close(fd)
        return nil, fmt.Errorf("ftruncate: %w", err)
    }
    base, err := unix.Mmap(fd, 0, total, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
    if err != nil {
        unix.Close(fd)
        return nil, fmt.Errorf("mmap: %w", err)
    }
    a := &Arena{fd: fd, base: base, size: total, name: name, geoms: geoms, offsets: offsets}
    for i, g := range geoms {
        a.initRing(a.offsets[i], g, leaseTTLMS)
    }
    slog.Info("fusion-shm arena created", "name", name, "rings", len(geoms), "bytes", total)
    return a, nil
}

func (a *Arena) initRing(ringBase int, g RingGeometry, ttl uint64) {
    hdr := a.base[ringBase : ringBase+headerSize]
    copy(hdr[0:8], Magic)
    binary.LittleEndian.PutUint32(hdr[8:12], LayoutVersion)
    binary.LittleEndian.PutUint32(hdr[12:16], uint32(g.NumSlots))
    binary.LittleEndian.PutUint64(hdr[16:24], uint64(g.SlotStride()))
    binary.LittleEndian.PutUint64(hdr[24:32], uint64(g.SlotOffset(0)))
    binary.LittleEndian.PutUint64(hdr[32:40], 0) // write_cursor
    binary.LittleEndian.PutUint64(hdr[40:48], 0) // active_epoch
    binary.LittleEndian.PutUint64(hdr[48:56], ttl)
    for i := 0; i < g.NumSlots; i++ {
        d := a.base[ringBase+g.descriptorOffset(i):][:descSize]
        for j := range d {
            d[j] = 0
        }
    }
}

func (g RingGeometry) descriptorOffset(index int) int {
    return DescriptorsOffset + index*descSize
}

// Fd returns the arena file descriptor for SCM_RIGHTS distribution.
func (a *Arena) Fd() int {
    return a.fd
}

// RingSlice returns the raw bytes of ring i (Rust consumers attach to the
// same offsets; Go never touches slot payloads).
func (a *Arena) RingSlice(i int) []byte {
    g := a.geoms[i]
    return a.base[a.offsets[i] : a.offsets[i]+g.TotalBytes()]
}

// ClearReaderBit removes a dead worker's reader bit (1<<workerID) from
// every descriptor of every ring (the UDS EOF reclamation path; the
// Rust-side Ring.reclaim_dead_worker is the reference implementation).
func (a *Arena) ClearReaderBit(workerID uint32) {
    bit := ^(uint64(1) << (workerID % 32))
    for ring := range a.geoms {
        g := a.geoms[ring]
        for i := 0; i < g.NumSlots; i++ {
            off := a.offsets[ring] + g.descriptorOffset(i)
            cell := (*atomic.Uint64)(unsafe.Pointer(&a.base[off]))
            for {
                word := cell.Load()
                if word&(1<<(workerID%32)) == 0 {
                    break
                }
                if cell.CompareAndSwap(word, word&bit) {
                    break
                }
            }
        }
    }
}

// Close munmaps and closes the fd (the name was already unlinked at
// Create; the kernel reclaims once every distributed fd is gone).
func (a *Arena) Close() error {
    if a.base != nil {
        if err := unix.Munmap(a.base); err != nil {
            slog.Warn("fusion-shm munmap failed", "error", err)
        }
        a.base = nil
    }
    return unix.Close(a.fd)
}
