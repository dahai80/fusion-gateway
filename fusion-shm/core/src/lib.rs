//! fusion-shm: anonymous POSIX slot-arena ring buffer (issue #953).
//!
//! Layout red lines (osagent-dual-1226 §4):
//! - control words / slot descriptors are `#[repr(C, align(128))]` (anti
//!   false sharing)
//! - RingHeader, slot offsets and slot_stride are aligned to 16 KB (macOS
//!   ARM64 page) so a future `MTLDevice.makeBuffer(bytesNoCopy:)` can wrap
//!   the data arena
//! - the control word is a single AtomicU64:
//!   `generation(30b) | state(2b) | reader_mask(32b)` with ARM64
//!   LDAR/STLR/CASAL semantics via Acquire/Release/CAS orderings
//! - publish is two-phase (CAS FREE->WRITING, copy, Release store READY);
//!   reader exit must CAS-verify the generation, never blind bit-clear

pub mod control;
pub mod layout;
pub mod ring;
pub mod shm;

pub use control::{ControlWord, SlotState};
pub use layout::{RingGeometry, RingHeader, SlotDescriptor, WorkerTableEntry, FSHM_MAGIC, PAGE_ALIGN};
pub use ring::{HashMode, Ring, RingError, ShmLeaseExpiredError};
pub use shm::ShmArena;
