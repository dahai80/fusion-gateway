//go:build darwin

package shm

import (
    "fmt"
    "log/slog"
    "syscall"
    "unsafe"

    "golang.org/x/sys/unix"
)

// shmCreateFD creates an anonymous shared-memory fd on darwin: shm_open
// O_CREAT|O_EXCL + ftruncate + immediate shm_unlink (the fd stays valid).
// The permission bits are passed as c_uint (ARM64 varargs requirement).
// x/sys has no ShmOpen wrapper, so this goes through raw syscalls
// (SYS_SHM_OPEN=266, SYS_SHM_UNLINK=267 on darwin/arm64).
func shmCreateFD(name string, total int) (int, error) {
    path := "/" + name // shm_open expects a POSIX name with leading slash
    if len(path) > 31 {
        return 0, fmt.Errorf("shm name %q exceeds macOS 31-byte limit", path)
    }
    namePtr, err := unix.BytePtrFromString(path)
    if err != nil {
        return 0, err
    }
    fdRaw, _, errno := unix.Syscall(unix.SYS_SHM_OPEN, uintptr(unsafe.Pointer(namePtr)),
        uintptr(unix.O_CREAT|unix.O_EXCL|unix.O_RDWR), uintptr(0o600))
    fd := int(fdRaw)
    if errno != 0 {
        return 0, fmt.Errorf("shm_open %s: %w", path, errno)
    }
    unlinkPtr, _ := unix.BytePtrFromString(path)
    if _, _, e2 := unix.Syscall(unix.SYS_SHM_UNLINK, uintptr(unsafe.Pointer(unlinkPtr)), 0, 0); e2 != 0 {
        // Name may linger; the fd still works and close() reclaims.
        slog.Warn("shm_unlink failed", "name", path, "error", e2.Error())
    }
    if err := syscall.Ftruncate(fd, int64(total)); err != nil {
        unix.Close(fd)
        return 0, fmt.Errorf("ftruncate: %w", err)
    }
    return fd, nil
}
