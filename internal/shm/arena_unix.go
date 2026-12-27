//go:build unix

// Arena: the gateway-owned anonymous shared-memory region (#953). The fd
// comes from shmCreateFD (platform-specific) and is never linked to a name
// after creation, so the kernel reclaims it once every distributed fd is
// closed.
package shm

import (
    "encoding/binary"
    "fmt"
    "log/slog"
    "os"
    "sync/atomic"

    "unsafe"

    "golang.org/x/sys/unix"
)

// Arena is one anonymous shared-memory region created by this process.
type Arena struct {
    fd      int
    base    []byte
    size    int
    geoms   []RingGeometry
    offsets []int // ring i starts at offsets[i]
}

// Create makes the arena (anonymous shm fd + ftruncate + mmap) and
// initializes every ring header.
func Create(seq uint64, leaseTTLMS uint64, geoms ...RingGeometry) (*Arena, error) {
    name := fmt.Sprintf("fshm_%d_%d", os.Getpid(), seq)
    total := 0
    offsets := make([]int, 0, len(geoms))
    for _, g := range geoms {
        offsets = append(offsets, total)
        total += g.TotalBytes()
    }

    fd, err := shmCreateFD(name, total)
    if err != nil {
        return nil, err
    }
    base, err := unix.Mmap(fd, 0, total, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
    if err != nil {
        unix.Close(fd)
        return nil, fmt.Errorf("mmap: %w", err)
    }
    a := &Arena{fd: fd, base: base, size: total, geoms: geoms, offsets: offsets}
    for i, g := range geoms {
        a.initRing(a.offsets[i], g, leaseTTLMS)
    }
    slog.Info("fusion-shm arena created", "rings", len(geoms), "bytes", total)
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

// Close munmaps and closes the fd (the fd is anonymous; the kernel
// reclaims once every distributed fd is gone).
func (a *Arena) Close() error {
    if a.base != nil {
        if err := unix.Munmap(a.base); err != nil {
            slog.Warn("fusion-shm munmap failed", "error", err)
        }
        a.base = nil
    }
    return unix.Close(a.fd)
}
