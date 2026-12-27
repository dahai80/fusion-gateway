//! Control word: a single AtomicU64 per slot.
//!
//! Bit layout (low to high): `reader_mask(32b) | state(2b) | generation(30b)`.
//! reader_mask sits in the low 32 bits so a reader enter/exit is one
//! `fetch_or` / CAS on the same word the writer CASes — no separate lock.
//! Generation guards the seqlock: readers capture it Acquire before the copy
//! and CAS-verify it after; writers bump it on every publish cycle.

use std::sync::atomic::{AtomicU64, Ordering};

pub const GEN_SHIFT: u32 = 34;
pub const STATE_SHIFT: u32 = 32;
pub const GEN_MASK: u64 = (1u64 << 30) - 1;
pub const STATE_MASK: u64 = (1u64 << 2) - 1;
pub const READER_MASK_MASK: u64 = (1u64 << 32) - 1;

pub const MAX_READERS_PER_SLOT: u64 = 32;

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
#[repr(u64)]
pub enum SlotState {
    Free = 0,
    Writing = 1,
    Ready = 2,
}

impl SlotState {
    fn from_bits(bits: u64) -> SlotState {
        match bits {
            1 => SlotState::Writing,
            2 => SlotState::Ready,
            _ => SlotState::Free,
        }
    }
}

pub struct ControlWord;

impl ControlWord {
    pub fn generation(word: u64) -> u64 {
        (word >> GEN_SHIFT) & GEN_MASK
    }

    pub fn state(word: u64) -> SlotState {
        SlotState::from_bits((word >> STATE_SHIFT) & STATE_MASK)
    }

    pub fn reader_mask(word: u64) -> u64 {
        word & READER_MASK_MASK
    }

    pub fn pack(generation: u64, state: SlotState, reader_mask: u64) -> u64 {
        ((generation & GEN_MASK) << GEN_SHIFT)
            | ((state as u64) << STATE_SHIFT)
            | (reader_mask & READER_MASK_MASK)
    }

    /// Two-phase publish, phase 1: claim an empty (or seized) slot for
    /// writing at the CURRENT generation. Fails if another writer won.
    pub fn cas_begin_write(cell: &AtomicU64, expected_generation: u64) -> bool {
        let expect = Self::pack(expected_generation, SlotState::Free, 0);
        cell.compare_exchange(
            expect,
            Self::pack(expected_generation, SlotState::Writing, 0),
            Ordering::AcqRel,
            Ordering::Acquire,
        )
        .is_ok()
    }

    /// Two-phase publish, phase 2: Release store READY at the same
    /// generation. Readers that captured the old word retry on the seqlock.
    pub fn release_ready(cell: &AtomicU64, generation: u64) {
        cell.store(
            Self::pack(generation, SlotState::Ready, 0),
            Ordering::Release,
        );
    }

    /// Reader enter on a READY slot: set our bit, then verify the generation
    /// is unchanged (seqlock tail check). Returns false if the writer bumped
    /// the generation between our snapshot and the bit set — caller must
    /// retry with a fresh snapshot.
    pub fn reader_enter(cell: &AtomicU64, reader_bit: u64, seen_generation: u64) -> bool {
        loop {
            let word = cell.load(Ordering::Acquire);
            if Self::state(word) != SlotState::Ready || Self::generation(word) != seen_generation {
                return false;
            }
            if Self::reader_mask(word) & reader_bit != 0 {
                // Bit already set (stale orphan from a dead reader): treat as
                // ours after the caller confirmed the worker is alive via
                // reclaim. Reaching here means a prior exit was lost.
                return true;
            }
            match cell.compare_exchange(
                word,
                word | reader_bit,
                Ordering::AcqRel,
                Ordering::Acquire,
            ) {
                Ok(_) => {
                    // Tail check: writer may have started a new cycle after
                    // our bit set but before we copy. Re-verify.
                    let after = cell.load(Ordering::Acquire);
                    return Self::generation(after) == seen_generation
                        && Self::state(after) == SlotState::Ready;
                }
                Err(_) => continue,
            }
        }
    }

    /// Reader exit: CAS-verify the generation, then clear our bit. Never a
    /// blind bit-clear (that could free a slot the writer already reclaimed
    /// under a NEW generation). Returns false if the generation moved — the
    /// bit we were going to clear belonged to a previous epoch and the
    /// writer already started over; nothing to do.
    pub fn reader_exit(cell: &AtomicU64, reader_bit: u64, seen_generation: u64) -> bool {
        loop {
            let word = cell.load(Ordering::Acquire);
            if Self::generation(word) != seen_generation {
                return false;
            }
            match cell.compare_exchange(
                word,
                word & !reader_bit,
                Ordering::AcqRel,
                Ordering::Acquire,
            ) {
                Ok(_) => return true,
                Err(_) => continue,
            }
        }
    }

    /// Orphan cleanup after a dead worker: clear ALL reader bits owned by
    /// any worker on this slot (UDS EOF path), only if the generation still
    /// matches the one the worker was seen at.
    pub fn clear_reader_mask(cell: &AtomicU64, seen_generation: u64) -> bool {
        loop {
            let word = cell.load(Ordering::Acquire);
            if Self::generation(word) != seen_generation {
                return false;
            }
            match cell.compare_exchange(
                word,
                word & !READER_MASK_MASK,
                Ordering::AcqRel,
                Ordering::Acquire,
            ) {
                Ok(_) => return true,
                Err(_) => continue,
            }
        }
    }

    /// Hard TTL seizure: a WRITING/READY slot past its expiry with no
    /// readers is force-reset to Free at a BUMPED generation, so any reader
    /// still copying fails its tail check (seqlock interception) and drops
    /// the frame with ShmLeaseExpiredError.
    pub fn seize_expired(cell: &AtomicU64, current_word: u64) -> bool {
        let generation = Self::generation(current_word);
        let expect = current_word;
        let next = Self::pack(generation.wrapping_add(1), SlotState::Free, 0);
        cell.compare_exchange(expect, next, Ordering::AcqRel, Ordering::Acquire)
            .is_ok()
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn pack_roundtrip() {
        let word = ControlWord::pack(123, SlotState::Ready, 0b1010);
        assert_eq!(ControlWord::generation(word), 123);
        assert_eq!(ControlWord::state(word), SlotState::Ready);
        assert_eq!(ControlWord::reader_mask(word), 0b1010);
    }

    #[test]
    fn generation_wraps_at_30_bits() {
        let word = ControlWord::pack((1u64 << 30) - 1, SlotState::Free, 0);
        assert_eq!(ControlWord::generation(word), (1u64 << 30) - 1);
        let bumped = ControlWord::pack(
            ControlWord::generation(word).wrapping_add(1),
            SlotState::Free,
            0,
        );
        assert_eq!(ControlWord::generation(bumped), 0);
    }

    #[test]
    fn two_phase_publish_and_reader_cycle() {
        let cell = AtomicU64::new(ControlWord::pack(5, SlotState::Free, 0));
        assert!(ControlWord::cas_begin_write(&cell, 5));
        assert!(!ControlWord::cas_begin_write(&cell, 5));
        ControlWord::release_ready(&cell, 5);
        let snap = cell.load(Ordering::Acquire);
        assert!(ControlWord::reader_enter(&cell, 1, 5));
        assert_eq!(ControlWord::reader_mask(cell.load(Ordering::Acquire)), 1);
        assert!(ControlWord::reader_exit(&cell, 1, 5));
        assert_eq!(ControlWord::reader_mask(cell.load(Ordering::Acquire)), 0);
        let _ = snap;
    }

    #[test]
    fn reader_enter_fails_on_generation_bump() {
        let cell = AtomicU64::new(ControlWord::pack(7, SlotState::Ready, 0));
        // Writer seizes and bumps under the reader's feet.
        let word = cell.load(Ordering::Acquire);
        assert!(ControlWord::seize_expired(&cell, word));
        assert!(!ControlWord::reader_enter(&cell, 1, 7));
    }

    #[test]
    fn reader_exit_blind_clear_is_prevented() {
        let cell = AtomicU64::new(ControlWord::pack(3, SlotState::Ready, 1));
        let word = cell.load(Ordering::Acquire);
        assert!(ControlWord::seize_expired(&cell, word));
        // Old-generation exit must NOT clear bits of the new cycle.
        assert!(!ControlWord::reader_exit(&cell, 1, 3));
        assert_eq!(
            ControlWord::reader_mask(cell.load(Ordering::Acquire)),
            0,
            "seize reset mask already"
        );
    }

    #[test]
    fn seize_requires_exact_word() {
        let cell = AtomicU64::new(ControlWord::pack(9, SlotState::Writing, 0));
        let stale = ControlWord::pack(8, SlotState::Writing, 0);
        assert!(!ControlWord::seize_expired(&cell, stale));
        let word = cell.load(Ordering::Acquire);
        assert!(ControlWord::seize_expired(&cell, word));
        assert_eq!(ControlWord::state(cell.load(Ordering::Acquire)), SlotState::Free);
        assert_eq!(ControlWord::generation(cell.load(Ordering::Acquire)), 10);
    }
}
