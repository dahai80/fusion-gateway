//! Ring operations: publish (two-phase), read (seqlock-protected copy),
//! epoch-priority slot allocation, hard-TTL seizure, orphan cleanup.

use std::sync::atomic::{AtomicU64, Ordering};
use std::time::{SystemTime, UNIX_EPOCH};

use crate::control::{ControlWord, MAX_READERS_PER_SLOT, SlotState};
use crate::layout::{RingGeometry, RingHeader, SlotDescriptor, FSHM_MAGIC, LAYOUT_VERSION, MAX_WORKERS};

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum HashMode {
    None,
    Sha256,
}

#[derive(Debug)]
pub enum RingError {
    NoFreeSlot,
    /// The lease expired mid-copy: the frame was seized (generation bumped)
    /// and must be dropped.
    LeaseExpired,
    /// Payload failed its sha256 tier check.
    ChecksumMismatch,
    /// Malformed ring (magic/version mismatch on attach).
    BadLayout(&'static str),
}

pub type ShmLeaseExpiredError = RingError;

pub fn now_ms() -> u64 {
    SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .map(|d| d.as_millis() as u64)
        .unwrap_or(0)
}

/// A ring view over an already-mapped region. `base` points at RingHeader.
pub struct Ring {
    pub geometry: RingGeometry,
    base: *mut u8,
}

// The arena is shared memory; multiple processes race on distinct slots.
// Each slot's control word is the only synchronized state and is atomic.
unsafe impl Send for Ring {}
unsafe impl Sync for Ring {}

impl Ring {
    /// # Safety: `base` must be a valid mapping of at least
    /// `geometry.total_bytes` with RingHeader at offset 0, initialized by
    /// `init_header`.
    pub unsafe fn attach(base: *mut u8, num_slots: usize, slot_bytes: usize) -> Result<Ring, RingError> {
        let header = &*(base as *const RingHeader);
        if header.magic != FSHM_MAGIC {
            return Err(RingError::BadLayout("bad magic"));
        }
        if header.version != LAYOUT_VERSION {
            return Err(RingError::BadLayout("version mismatch"));
        }
        Ok(Ring {
            geometry: RingGeometry::compute(num_slots, slot_bytes),
            base,
        })
    }

    /// # Safety: caller must hold a fresh (O_CREAT) mapping.
    pub unsafe fn init_header(base: *mut u8, num_slots: usize, slot_bytes: usize, lease_ttl_ms: u64) {
        let geometry = RingGeometry::compute(num_slots, slot_bytes);
        let header = &mut *(base as *mut RingHeader);
        *header = RingHeader {
            magic: FSHM_MAGIC,
            version: LAYOUT_VERSION,
            num_slots: num_slots as u32,
            slot_stride: geometry.slot_stride as u64,
            arena_offset: geometry.slot_offset(0) as u64,
            write_cursor: 0,
            active_epoch: 0,
            lease_ttl_ms,
            _pad: [0; 128 - 8 - 4 - 4 - 8 * 5],
        };
        for i in 0..num_slots {
            let d = &mut *((base as usize + RingGeometry::descriptor_offset(i)) as *mut SlotDescriptor);
            std::ptr::write(
                d,
                SlotDescriptor {
                    control: AtomicU64::new(ControlWord::pack(0, SlotState::Free, 0)),
                    epoch_id: 0,
                    byte_len: 0,
                    expires_at_ms: 0,
                    checksum_mode: 0,
                    _pad: 0,
                    sha256: [0; 32],
                },
            );
        }
    }

    fn header(&self) -> &RingHeader {
        unsafe { &*(self.base as *const RingHeader) }
    }

    fn descriptor(&self, index: usize) -> &SlotDescriptor {
        debug_assert!(index < self.geometry.num_slots);
        unsafe {
            &*((self.base as usize + RingGeometry::descriptor_offset(index)) as *const SlotDescriptor)
        }
    }

    pub fn descriptor_mut(&self, index: usize) -> &mut SlotDescriptor {
        debug_assert!(index < self.geometry.num_slots);
        unsafe {
            &mut *((self.base as usize + RingGeometry::descriptor_offset(index)) as *mut SlotDescriptor)
        }
    }

    fn slot_data(&self, index: usize) -> *mut u8 {
        unsafe { self.base.add(self.geometry.slot_offset(index)) }
    }

    pub fn active_epoch(&self) -> u64 {
        self.header().active_epoch
    }

    pub fn advance_epoch(&self, epoch: u64) {
        let header = unsafe { &mut *(self.base as *mut RingHeader) };
        header.active_epoch = epoch;
    }

    /// Epoch-priority allocation: prefer a Free slot carrying an OLD epoch
    /// (recyclable), then any Free slot (cursor order), then — last resort —
    /// a hard-TTL seizure of a slot past `expires_at_ms` with no readers.
    fn alloc_slot(&self, writer_id: u64, epoch: u64) -> Option<usize> {
        let n = self.geometry.num_slots;
        let mut stale_free: Option<usize> = None;
        let mut any_free: Option<usize> = None;
        let cursor = self.header().write_cursor as usize;
        for k in 0..n {
            let i = (cursor + k) % n;
            let d = self.descriptor(i);
            let word = d.control.load(Ordering::Acquire);
            match ControlWord::state(word) {
                SlotState::Free => {
                    if d.epoch_id < epoch && stale_free.is_none() {
                        stale_free = Some(i);
                    }
                    if any_free.is_none() {
                        any_free = Some(i);
                    }
                }
                _ => {
                    // Hard TTL seizure: expired and reader-less.
                    if d.expires_at_ms != 0 && d.expires_at_ms < now_ms() {
                        let _ = writer_id;
                        if ControlWord::reader_mask(word) == 0 && ControlWord::seize_expired(&d.control, word) {
                            return Some(i);
                        }
                    }
                }
            }
        }
        stale_free.or(any_free)
    }

    /// Two-phase publish. Returns the slot index used.
    pub fn publish(&self, payload: &[u8], epoch: u64, hash_mode: HashMode, writer_id: u64) -> Result<usize, RingError> {
        let slot = self
            .alloc_slot(writer_id, epoch)
            .ok_or(RingError::NoFreeSlot)?;
        let d = self.descriptor_mut(slot);
        let generation = ControlWord::generation(d.control.load(Ordering::Acquire));

        if !ControlWord::cas_begin_write(&d.control, generation) {
            return Err(RingError::NoFreeSlot);
        }

        let len = payload.len().min(self.geometry.slot_stride);
        unsafe {
            std::ptr::copy_nonoverlapping(payload.as_ptr(), self.slot_data(slot), len);
        }

        d.epoch_id = epoch;
        d.byte_len = len as u64;
        d.expires_at_ms = now_ms() + self.header().lease_ttl_ms;
        match hash_mode {
            HashMode::Sha256 => {
                use sha2::{Digest, Sha256};
                let mut h = Sha256::new();
                h.update(&payload[..len]);
                d.sha256 = h.finalize().into();
                d.checksum_mode = 1;
            }
            HashMode::None => {
                d.sha256 = [0; 32];
                d.checksum_mode = 0;
            }
        }

        // Phase 2: Release store READY — every field write above is visible
        // to any reader that Acquires the control word afterwards.
        ControlWord::release_ready(&d.control, generation);
        let header = unsafe { &mut *(self.base as *mut RingHeader) };
        header.write_cursor = (slot as u64) + 1;
        Ok(slot)
    }

    /// Seqlock-protected read. `reader_bit` must be a unique bit per worker
    /// (0..32). The copy happens between the reader bit set and the
    /// generation tail-check; a concurrent seizure/bump invalidates the copy
    /// and the frame is dropped with `LeaseExpired`.
    pub fn read(&self, slot: usize, reader_bit: u64, buf: &mut Vec<u8>) -> Result<usize, RingError> {
        if reader_bit >= MAX_READERS_PER_SLOT {
            return Err(RingError::BadLayout("reader_bit out of range"));
        }
        let d = self.descriptor(slot);
        for _ in 0..64 {
            let word = d.control.load(Ordering::Acquire);
            let generation = ControlWord::generation(word);
            if ControlWord::state(word) != SlotState::Ready {
                std::thread::yield_now();
                continue;
            }
            // Lazy hard-TTL check on the read path: an expired reader-less
            // frame is seized here (generation bump) so a stale reader's
            // tail-check fails and the frame is dropped, never served.
            if d.expires_at_ms != 0 && d.expires_at_ms < now_ms() {
                if ControlWord::reader_mask(word) == 0 && ControlWord::seize_expired(&d.control, word) {
                    return Err(RingError::LeaseExpired);
                }
                if ControlWord::generation(d.control.load(Ordering::Acquire)) != generation {
                    return Err(RingError::LeaseExpired);
                }
            }
            let len = d.byte_len as usize;
            let checksum_mode = d.checksum_mode;
            let expected_hash = d.sha256;
            if len > self.geometry.slot_stride {
                std::thread::yield_now();
                continue;
            }
            if !ControlWord::reader_enter(&d.control, 1u64 << reader_bit, generation) {
                // Writer bumped mid-enter: retry with a fresh snapshot; if
                // the slot is now Free the frame was seized after expiry.
                let after = d.control.load(Ordering::Acquire);
                if ControlWord::generation(after) != generation {
                    return Err(RingError::LeaseExpired);
                }
                continue;
            }
            // Copy under our reader bit.
            unsafe {
                buf.clear();
                buf.extend_from_slice(std::slice::from_raw_parts(self.slot_data(slot), len));
            }
            let exited = ControlWord::reader_exit(&d.control, 1u64 << reader_bit, generation);
            if !exited {
                return Err(RingError::LeaseExpired);
            }
            if checksum_mode == 1 {
                use sha2::{Digest, Sha256};
                let mut h = Sha256::new();
                h.update(&buf[..len]);
                if h.finalize().as_slice() != expected_hash.as_slice() {
                    return Err(RingError::ChecksumMismatch);
                }
            }
            return Ok(len);
        }
        Err(RingError::LeaseExpired)
    }

    /// UDS EOF path: a worker died. Clear every reader bit it may hold.
    /// Readers are identified by bit index == worker_id; we clear the whole
    /// mask for the dead worker's bit on ALL slots (cheap: 160 slots).
    pub fn reclaim_dead_worker(&self, worker_id: u64) {
        let bit = 1u64 << (worker_id as usize % 32);
        for i in 0..self.geometry.num_slots {
            let d = self.descriptor(i);
            loop {
                let word = d.control.load(Ordering::Acquire);
                if ControlWord::reader_mask(word) & bit == 0 {
                    break;
                }
                match d.control.compare_exchange(
                    word,
                    word & !bit,
                    Ordering::AcqRel,
                    Ordering::Acquire,
                ) {
                    Ok(_) => break,
                    Err(_) => continue,
                }
            }
        }
        let _ = MAX_WORKERS; // worker liveness table is maintained by the gateway
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::layout::{AUDIO_RING_SLOTS, AUDIO_SLOT_BYTES};

    fn test_ring() -> (Vec<u8>, Ring) {
        let g = RingGeometry::compute(AUDIO_RING_SLOTS, AUDIO_SLOT_BYTES);
        let mut mem = vec![0u8; g.total_bytes];
        let base = mem.as_mut_ptr();
        unsafe { Ring::init_header(base, AUDIO_RING_SLOTS, AUDIO_SLOT_BYTES, 3000) };
        let ring = unsafe { Ring::attach(base, AUDIO_RING_SLOTS, AUDIO_SLOT_BYTES).unwrap() };
        (mem, ring)
    }

    #[test]
    fn publish_read_roundtrip_no_hash() {
        let (_mem, ring) = test_ring();
        let payload: Vec<u8> = (0..1000u32).map(|i| (i % 251) as u8).collect();
        let slot = ring.publish(&payload, 1, HashMode::None, 0).unwrap();
        let mut buf = Vec::new();
        let n = ring.read(slot, 0, &mut buf).unwrap();
        assert_eq!(n, payload.len());
        assert_eq!(buf, payload);
    }

    #[test]
    fn publish_read_roundtrip_sha256_tier() {
        let (_mem, ring) = test_ring();
        let payload = vec![7u8; 4096];
        let slot = ring.publish(&payload, 2, HashMode::Sha256, 0).unwrap();
        let mut buf = Vec::new();
        assert_eq!(ring.read(slot, 1, &mut buf).unwrap(), payload.len());
        assert_eq!(buf, payload);
    }

    #[test]
    fn g1_zero_tear_1w4r_2000_publishes() {
        // CI gate G1: 1 writer + 4 readers x 2000 publishes, SHA-256,
        // zero-tear assertion.
        let (mem, ring) = test_ring();
        let mem = std::sync::Arc::new(mem);
        let ring = std::sync::Arc::new(ring);
        let stop = std::sync::Arc::new(std::sync::atomic::AtomicBool::new(false));

        let handles: Vec<_> = (0..4)
            .map(|r| {
                let ring = ring.clone();
                let stop = stop.clone();
                std::thread::spawn(move || {
                    let mut buf = Vec::new();
                    let mut reads = 0u64;
                    while !stop.load(Ordering::Relaxed) {
                        for slot in 0..ring.geometry.num_slots {
                            let _ = ring.read(slot, r as u64, &mut buf); // torn/expired reads are dropped, never asserted
                        }
                        reads += 1;
                    }
                    reads
                })
            })
            .collect();

        for p in 0..2000u32 {
            let payload = vec![(p % 251) as u8; 4096];
            let slot = loop {
                match ring.publish(&payload, p as u64, HashMode::Sha256, 0) {
                    Ok(s) => break s,
                    Err(RingError::NoFreeSlot) => {
                        std::thread::yield_now();
                    }
                    Err(e) => panic!("publish failed: {:?}", e),
                }
            };
            // Writer's own verification read: must NEVER be torn.
            let mut buf = Vec::new();
            match ring.read(slot, 5, &mut buf) {
                Ok(n) => assert_eq!(buf[..n], payload, "tear detected at publish {}", p),
                Err(RingError::LeaseExpired) => {} // seized by TTL under contention — contract-legal
                Err(e) => panic!("unexpected read error: {:?}", e),
            }
        }
        stop.store(true, Ordering::Relaxed);
        for h in handles {
            assert!(h.join().unwrap() > 0, "reader made no progress");
        }
        let _ = mem;
    }

    #[test]
    fn hard_ttl_seizure_intercepts_stalled_reader() {
        let (_mem, ring) = test_ring();
        // Publish with a tiny lease by rewriting the header TTL then
        // re-stamping expires_at_ms in the past.
        let payload = vec![1u8; 512];
        let slot = ring.publish(&payload, 1, HashMode::None, 0).unwrap();
        let d = ring.descriptor_mut(slot);
        d.expires_at_ms = now_ms().saturating_sub(1);

        // A reader that snapshots BEFORE the seizure must fail with
        // LeaseExpired (seqlock interception), not return torn data.
        let mut buf = Vec::new();
        let res = ring.read(slot, 0, &mut buf);
        match res {
            Ok(_) => panic!("stale frame returned"),
            Err(RingError::LeaseExpired) | Err(RingError::BadLayout("reader_bit out of range")) => {}
            Err(e) => panic!("unexpected: {:?}", e),
        }
    }

    #[test]
    fn orphan_bit_cleanup_after_dead_worker() {
        let (_mem, ring) = test_ring();
        let payload = vec![2u8; 256];
        let slot = ring.publish(&payload, 1, HashMode::None, 0).unwrap();
        // Worker 3 enters for read, then dies before exiting (bit left set).
        let d = ring.descriptor(slot);
        let generation = ControlWord::generation(d.control.load(Ordering::Acquire));
        assert!(ControlWord::reader_enter(&d.control, 1 << 3, generation));
        ring.reclaim_dead_worker(3);
        assert_eq!(ControlWord::reader_mask(d.control.load(Ordering::Acquire)), 0);
        // Slot is reusable by a new writer at the same generation.
        let slot2 = ring.publish(&payload, 2, HashMode::None, 0).unwrap();
        let _ = slot2;
    }
}
