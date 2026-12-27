//! POSIX anonymous shared-memory arena: `shm_open(O_CREAT|O_EXCL)` +
//! `ftruncate` + `mmap(MAP_SHARED)` + immediate `shm_unlink`, so the kernel
//! reclaims when every holder exits. The fd is distributed only via UDS
//! SCM_RIGHTS (`send_fd`/`recv_fd`) — never a name in the filesystem.

use std::ffi::CString;

use std::os::unix::io::{AsRawFd, RawFd};

use crate::layout::PAGE_ALIGN;

const NAME_MAX_MACOS: usize = 31; // macOS PSHM name limit

pub struct ShmArena {
    pub fd: RawFd,
    pub base: *mut u8,
    pub size: usize,
    name: String,
}

// The mapping is process-global shared state; raw pointers are fine here
// because the arena outlives the struct and every access is slot-atomic.
unsafe impl Send for ShmArena {}
unsafe impl Sync for ShmArena {}

impl ShmArena {
    /// Create an anonymous arena. Name is `/fshm_<pid>_<seq>` (<= 31 bytes
    /// on macOS); the permission bits are passed as c_uint (ARM64 varargs
    /// requirement). The name is unlinked immediately — the fd is the only
    /// handle.
    pub fn create(seq: u64, size: usize) -> std::io::Result<ShmArena> {
        let name = format!("/fshm_{}_{}", std::process::id(), seq);
        assert!(
            name.len() <= NAME_MAX_MACOS,
            "shm name exceeds macOS 31-byte limit"
        );
        let c = CString::new(name.clone()).unwrap();
        // macOS varargs ABI: mode_t must be c_uint.
        let fd = unsafe { libc::shm_open(c.as_ptr(), libc::O_CREAT | libc::O_EXCL | libc::O_RDWR, 0o600 as libc::c_uint) };
        if fd < 0 {
            return Err(std::io::Error::last_os_error());
        }
        // Best-effort unlink now; even if it fails, close() cleanup still
        // reclaims once every holder exits (only the name would linger).
        unsafe { libc::shm_unlink(c.as_ptr()) };
        if unsafe { libc::ftruncate(fd, size as libc::off_t) } != 0 {
            let err = std::io::Error::last_os_error();
            unsafe { libc::close(fd) };
            return Err(err);
        }
        let base = unsafe {
            libc::mmap(
                std::ptr::null_mut(),
                size,
                libc::PROT_READ | libc::PROT_WRITE,
                libc::MAP_SHARED,
                fd,
                0,
            )
        };
        if base == libc::MAP_FAILED {
            let err = std::io::Error::last_os_error();
            unsafe { libc::close(fd) };
            return Err(err);
        }
        Ok(ShmArena {
            fd,
            base: base as *mut u8,
            size,
            name,
        })
    }

    /// # Safety: attach an fd received via SCM_RIGHTS. The fd ownership
    /// moves here and is closed on drop.
    pub unsafe fn from_fd(fd: RawFd, size: usize) -> std::io::Result<ShmArena> {
        let base = libc::mmap(
            std::ptr::null_mut(),
            size,
            libc::PROT_READ | libc::PROT_WRITE,
            libc::MAP_SHARED,
            fd,
            0,
        );
        if base == libc::MAP_FAILED {
            let err = std::io::Error::last_os_error();
            libc::close(fd);
            return Err(err);
        }
        Ok(ShmArena {
            fd,
            base: base as *mut u8,
            size,
            name: String::new(),
        })
    }

    pub fn name(&self) -> &str {
        &self.name
    }

    pub fn is_page_aligned(&self) -> bool {
        self.size % PAGE_ALIGN == 0
    }
}

impl Drop for ShmArena {
    fn drop(&mut self) {
        unsafe {
            libc::munmap(self.base as *mut libc::c_void, self.size);
            libc::close(self.fd);
        }
    }
}

/// Send one fd (plus a small config payload) over a Unix stream socket via
/// SCM_RIGHTS: one sendmsg carrying the payload as normal data and the fd
/// as ancillary data, so payload and fd arrive atomically.
pub fn send_fd(
    stream: &mut std::os::unix::net::UnixStream,
    fd: RawFd,
    payload: &[u8],
) -> std::io::Result<()> {
    let mut msg: libc::msghdr = unsafe { std::mem::zeroed() };



    // Payload as writable iovec: sendmsg takes const iovec on most targets;
    // build it manually to stay portable.
    let mut payload_copy = payload.to_vec();
    let mut iov = libc::iovec {
        iov_base: payload_copy.as_mut_ptr() as *mut libc::c_void,
        iov_len: payload_copy.len(),
    };
    msg.msg_iov = &mut iov as *mut libc::iovec;
    msg.msg_iovlen = 1;

    let mut cmsg_buf = [0u8; unsafe { libc::CMSG_SPACE(4) as usize }];
    msg.msg_control = cmsg_buf.as_mut_ptr() as *mut libc::c_void;
    msg.msg_controllen = cmsg_buf.len() as u32;

    let cmsg = unsafe { libc::CMSG_FIRSTHDR(&msg) };
    unsafe {
        (*cmsg).cmsg_level = libc::SOL_SOCKET;
        (*cmsg).cmsg_type = libc::SCM_RIGHTS;
        (*cmsg).cmsg_len = libc::CMSG_LEN(4);
        std::ptr::copy_nonoverlapping(
            fd as *const libc::c_int,
            libc::CMSG_DATA(cmsg) as *mut libc::c_int,
            1,
        );
    }

    let n = unsafe { libc::sendmsg(stream.as_raw_fd(), &msg, 0) };
    if n < 0 {
        return Err(std::io::Error::last_os_error());
    }
    Ok(())
}

/// Receive one fd (plus payload) sent by [`send_fd`]. Returns the payload
/// and the received fd (owned by the caller).
pub fn recv_fd(
    stream: &mut std::os::unix::net::UnixStream,
    payload_len: usize,
) -> std::io::Result<(RawFd, Vec<u8>)> {
    let mut payload = vec![0u8; payload_len];
    let mut iov = libc::iovec {
        iov_base: payload.as_mut_ptr() as *mut libc::c_void,
        iov_len: payload.len(),
    };
    let mut msg: libc::msghdr = unsafe { std::mem::zeroed() };
    msg.msg_iov = &mut iov as *mut libc::iovec;
    msg.msg_iovlen = 1;

    let mut cmsg_buf = [0u8; unsafe { libc::CMSG_SPACE(4) as usize }];
    msg.msg_control = cmsg_buf.as_mut_ptr() as *mut libc::c_void;
    msg.msg_controllen = cmsg_buf.len() as u32;

    let n = unsafe { libc::recvmsg(stream.as_raw_fd(), &mut msg, 0) };
    if n < 0 {
        return Err(std::io::Error::last_os_error());
    }
    payload.truncate(n as usize);

    let mut cmsg = unsafe { libc::CMSG_FIRSTHDR(&msg) };
    let mut fd: RawFd = -1;
    while !cmsg.is_null() {
        unsafe {
            if (*cmsg).cmsg_level == libc::SOL_SOCKET && (*cmsg).cmsg_type == libc::SCM_RIGHTS {
                std::ptr::copy_nonoverlapping(
                    libc::CMSG_DATA(cmsg) as *const libc::c_int,
                    &mut fd as *mut libc::c_int,
                    1,
                );
            }
            cmsg = libc::CMSG_NXTHDR(&msg, cmsg);
        }
    }
    if fd < 0 {
        return Err(std::io::Error::new(
            std::io::ErrorKind::UnexpectedEof,
            "no fd in ancillary data",
        ));
    }
    Ok((fd, payload))
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::layout::{RingGeometry, AUDIO_RING_SLOTS, AUDIO_SLOT_BYTES};

    #[test]
    fn create_maps_and_unlinks_name() {
        let g = RingGeometry::compute(AUDIO_RING_SLOTS, AUDIO_SLOT_BYTES);
        let arena = ShmArena::create(42, g.total_bytes).expect("create");
        assert!(arena.name().starts_with("/fshm_"));
        assert!(arena.name().len() <= 31);
        assert!(arena.is_page_aligned());
        // The name is already unlinked: creating the same seq again works.
        drop(arena);
        let again = ShmArena::create(42, g.total_bytes).expect("recreate same seq");
        drop(again);
    }
}
