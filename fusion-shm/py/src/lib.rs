//! PyO3 bindings for fusion-shm (#953). Surface kept deliberately small:
//! open/publish/read/reclaim/advance_epoch. Publish copies with the GIL
//! released; read copies into a fresh Python bytes object, also GIL-free on
//! the copy itself.

use std::sync::Arc;

use pyo3::exceptions::{PyRuntimeError, PyValueError};
use pyo3::prelude::*;
use pyo3::types::PyBytes;

use fusion_shm::{HashMode, Ring, RingError, ShmArena};

struct ArenaState {
    _arena: ShmArena,
    ring: Ring,
}

#[pyclass]
struct FusionShm {
    state: Arc<StdMutex<ArenaState>>,
}

// std Mutex wrapper to keep pyo3 0.22 send/sync bounds simple.
type StdMutex<T> = std::sync::Mutex<T>;

fn to_pyerr(e: RingError) -> PyErr {
    let msg = format!("{e:?}");
    match e {
        RingError::LeaseExpired => PyValueError::new_err(format!("ShmLeaseExpiredError: {msg}")),
        _other => PyRuntimeError::new_err(format!("fusion-shm error: {msg:?}")),
    }
}

#[pymethods]
impl FusionShm {
    #[new]
    #[pyo3(signature = (num_slots, slot_bytes, ttl_ms = 3000))]
    fn new(num_slots: usize, slot_bytes: usize, ttl_ms: u64) -> PyResult<Self> {
        let geometry = fusion_shm::RingGeometry::compute(num_slots, slot_bytes);
        let arena = ShmArena::create(fresh_seq(), geometry.total_bytes)
            .map_err(|e| PyRuntimeError::new_err(format!("shm create failed: {e}")))?;
        unsafe {
            Ring::init_header(arena.base, num_slots, slot_bytes, ttl_ms);
        }
        let ring = unsafe { Ring::attach(arena.base, num_slots, slot_bytes) }.map_err(to_pyerr)?;
        Ok(FusionShm {
            state: Arc::new(StdMutex::new(ArenaState { _arena: arena, ring })),
        })
    }

    /// Two-phase publish with the GIL released during the copy/hash.
    fn publish(&self, py: Python<'_>, payload: &[u8], epoch: u64, hash: bool, writer_id: u64) -> PyResult<usize> {
        let mode = if hash { HashMode::Sha256 } else { HashMode::None };
        let state = self.state.clone();
        py.allow_threads(move || {
            let st = state.lock().unwrap();
            st.ring.publish(payload, epoch, mode, writer_id).map_err(to_pyerr)
        })
    }

    /// Seqlock-protected read; returns bytes or raises ShmLeaseExpiredError.
    fn read<'py>(&self, py: Python<'py>, slot: usize, reader_id: u64) -> PyResult<Bound<'py, PyBytes>> {
        let state = self.state.clone();
        let data: Vec<u8> = py.allow_threads(move || {
            let st = state.lock().unwrap();
            let mut buf = Vec::new();
            let n = st.ring.read(slot, reader_id, &mut buf).map_err(to_pyerr)?;
            buf.truncate(n);
            Ok::<Vec<u8>, PyErr>(buf)
        })?;
        Ok(PyBytes::new_bound(py, &data))
    }

    /// UDS EOF path: clear a dead worker's reader bits on every slot.
    fn reclaim_dead_worker(&self, py: Python<'_>, worker_id: u64) -> PyResult<()> {
        let state = self.state.clone();
        py.allow_threads(move || {
            let st = state.lock().unwrap();
            st.ring.reclaim_dead_worker(worker_id);
            Ok(())
        })
    }

    fn advance_epoch(&self, epoch: u64) -> PyResult<()> {
        self.state.lock().unwrap().ring.advance_epoch(epoch);
        Ok(())
    }

    fn active_epoch(&self) -> PyResult<u64> {
        Ok(self.state.lock().unwrap().ring.active_epoch())
    }

    fn num_slots(&self) -> PyResult<usize> {
        Ok(self.state.lock().unwrap().ring.geometry.num_slots)
    }
}

fn fresh_seq() -> u64 {
    use std::sync::atomic::{AtomicU64, Ordering};
    static SEQ: AtomicU64 = AtomicU64::new(1);
    SEQ.fetch_add(1, Ordering::Relaxed)
}

#[pymodule]
fn fusion_shm_py(m: &Bound<'_, PyModule>) -> PyResult<()> {
    m.add_class::<FusionShm>()?;
    Ok(())
}

#[cfg(test)]
mod tests {
    // The cdylib has no unit tests of its own; correctness is covered by the
    // core crate (16 tests incl. the G1 zero-tear gate) and the Python
    // smoke in scripts/.
}
