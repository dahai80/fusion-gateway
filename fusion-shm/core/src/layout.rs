//! On-wire layout. All offsets are 16 KB aligned (macOS ARM64 page) so the
//! data arena can later be wrapped by `MTLDevice.makeBuffer(bytesNoCopy:)`.

pub const FSHM_MAGIC: [u8; 8] = *b"FSHM0001";
pub const LAYOUT_VERSION: u32 = 1;

/// macOS ARM64 page size; every region boundary is a multiple of this.
pub const PAGE_ALIGN: usize = 16 * 1024;

/// Descriptor table starts at a fixed offset so the header can grow without
/// breaking cross-version attach.
pub const DESCRIPTORS_OFFSET: usize = 0x4000;

/// Worker table: 32 workers, 128 B each (worker_id 31 is reserved for the
/// gateway remote encoder).
pub const MAX_WORKERS: usize = 32;
pub const WORKER_ENTRY_SIZE: usize = 128;
pub const WORKER_ID_REMOTE_ENCODER: u32 = 31;

pub const MAX_SLOTS: usize = 1024;

/// Pools from the contract: video 32 x 8 MB (256 MB), audio 128 x 64 KB
/// (8 MB).
pub const VIDEO_RING_SLOTS: usize = 32;
pub const VIDEO_SLOT_BYTES: usize = 8 * 1024 * 1024;
pub const AUDIO_RING_SLOTS: usize = 128;
pub const AUDIO_SLOT_BYTES: usize = 64 * 1024;

#[repr(C, align(128))]
#[derive(Clone, Copy)]
pub struct RingHeader {
    pub magic: [u8; 8],
    pub version: u32,
    pub num_slots: u32,
    /// Stride of ONE slot: descriptor-referenced data slot size, 16 KB
    /// aligned.
    pub slot_stride: u64,
    /// Offset from ring base to the first data slot.
    pub arena_offset: u64,
    /// Monotonic cursor: writers prefer `cursor++ % num_slots` when free.
    pub write_cursor: u64,
    /// Current epoch (fence id from the #946 event bus). Slots with
    /// `epoch_id < active_epoch` are first reclamation candidates.
    pub active_epoch: u64,
    /// Hard TTL in ms after which a stalled writer/reader slot is seized.
    pub lease_ttl_ms: u64,
    pub _pad: [u8; 128 - 8 - 4 - 4 - 8 * 5],
}

#[repr(C, align(128))]
#[derive(Clone, Copy)]
pub struct WorkerTableEntry {
    pub worker_id: u32,
    pub alive: u32,
    pub last_seen_ms: u64,
    pub _pad: [u8; 128 - 16],
}

#[repr(C, align(128))]
pub struct SlotDescriptor {
    /// Single AtomicU64 control word: generation | state | reader_mask.
    pub control: std::sync::atomic::AtomicU64,
    /// Epoch this frame belongs to (fence id).
    pub epoch_id: u64,
    /// Payload length in bytes written by the producer.
    pub byte_len: u64,
    /// Wall-clock ms after which the lease may be hard-seized.
    pub expires_at_ms: u64,
    /// checksum_mode: 0 = none (generation check only, 4K hot path),
    /// 1 = sha256 (ROI/audit frames < 4 MB).
    pub checksum_mode: u32,
    pub _pad: u32,
    /// sha256 of the payload when checksum_mode == 1.
    pub sha256: [u8; 32],
}

pub const SLOT_DESCRIPTOR_SIZE: usize = std::mem::size_of::<SlotDescriptor>();

pub struct RingGeometry {
    pub num_slots: usize,
    pub slot_stride: usize,
    pub total_bytes: usize,
}

impl RingGeometry {
    /// Compute the full ring size: header block (16 KB, holds RingHeader +
    /// WorkerTable), descriptor table (16 KB aligned), then N data slots
    /// each 16 KB aligned.
    pub fn compute(num_slots: usize, slot_bytes: usize) -> RingGeometry {
        assert!(num_slots >= 1 && num_slots <= MAX_SLOTS);
        let slot_stride = round_up(slot_bytes, PAGE_ALIGN);
        let desc_end = DESCRIPTORS_OFFSET + num_slots * SLOT_DESCRIPTOR_SIZE;
        let arena_offset = round_up(desc_end, PAGE_ALIGN);
        RingGeometry {
            num_slots,
            slot_stride,
            total_bytes: arena_offset + num_slots * slot_stride,
        }
    }

    pub fn descriptor_offset(index: usize) -> usize {
        DESCRIPTORS_OFFSET + index * SLOT_DESCRIPTOR_SIZE
    }

    pub fn slot_offset(&self, index: usize) -> usize {
        let desc_end = DESCRIPTORS_OFFSET + self.num_slots * SLOT_DESCRIPTOR_SIZE;
        round_up(desc_end, PAGE_ALIGN) + index * self.slot_stride
    }
}

fn round_up(v: usize, align: usize) -> usize {
    (v + align - 1) / align * align
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn header_and_descriptors_are_128_aligned() {
        assert_eq!(std::mem::size_of::<RingHeader>(), 128);
        assert_eq!(std::mem::size_of::<WorkerTableEntry>(), 128);
        assert_eq!(SLOT_DESCRIPTOR_SIZE % 128, 0);
    }

    #[test]
    fn video_ring_geometry_matches_contract() {
        let g = RingGeometry::compute(VIDEO_RING_SLOTS, VIDEO_SLOT_BYTES);
        // 32 slots of exactly 8 MB each (already 16 KB aligned).
        assert_eq!(g.slot_stride, VIDEO_SLOT_BYTES);
        assert_eq!(g.slot_offset(0) % PAGE_ALIGN, 0);
        assert_eq!(g.slot_offset(1) - g.slot_offset(0), VIDEO_SLOT_BYTES);
    }

    #[test]
    fn audio_ring_geometry_matches_contract() {
        let g = RingGeometry::compute(AUDIO_RING_SLOTS, AUDIO_SLOT_BYTES);
        // 64 KB slots are already 16 KB aligned: stride stays 64 KB.
        assert_eq!(g.slot_stride, AUDIO_SLOT_BYTES);
        assert_eq!(g.total_bytes % PAGE_ALIGN, 0);
    }

    #[test]
    fn descriptors_fit_in_fixed_band_for_small_rings() {
        let g = RingGeometry::compute(VIDEO_RING_SLOTS, VIDEO_SLOT_BYTES);
        assert_eq!(g.slot_offset(0), round_up(DESCRIPTORS_OFFSET + VIDEO_RING_SLOTS * SLOT_DESCRIPTOR_SIZE, PAGE_ALIGN));
        assert_eq!(RingGeometry::descriptor_offset(0), DESCRIPTORS_OFFSET);
    }
}
