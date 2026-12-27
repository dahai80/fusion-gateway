// Package shm implements the Go anchor side of fusion-shm (#953): the
// gateway is the anchor process that creates the anonymous slot-arena and
// distributes the fd to workers via UDS SCM_RIGHTS. The Rust crate
// (fusion-shm/core) is the reference implementation for the consumers;
// this package mirrors its binary layout exactly.
//
// Layout red lines (must match fusion-shm/core/src/layout.rs):
//   - RingHeader and SlotDescriptor are 128-byte aligned blocks
//   - descriptor table starts at 0x4000; data slots follow, 16 KB aligned
//   - control word: generation(30b) | state(2b) | reader_mask(32b)
//
// Platform split: the arena itself needs an anonymous shared-memory fd —
// shm_open on darwin, memfd_create on linux, unsupported elsewhere
// (windows compiles against a fail-closed stub; the anchor is darwin/linux
// only, matching the release targets that can actually run it).
package shm

const (
    Magic             = "FSHM0001"
    LayoutVersion     = 1
    PageSize          = 16 * 1024 // macOS ARM64 page
    DescriptorsOffset = 0x4000

    SlotFree    = 0
    SlotWriting = 1
    SlotReady   = 2

    MaxWorkers     = 32
    WorkerIDRemote = 31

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

func (g RingGeometry) descriptorOffset(index int) int {
    return DescriptorsOffset + index*descSize
}

func (g RingGeometry) SlotOffset(index int) int {
    return g.roundUp(g.descriptorEnd(), PageSize) + index*g.SlotStride()
}

func (g RingGeometry) TotalBytes() int {
    return g.roundUp(g.descriptorEnd(), PageSize) + g.NumSlots*g.SlotStride()
}
