//go:build linux

package shm

import (
    "fmt"

    "golang.org/x/sys/unix"
)

// shmCreateFD creates an anonymous shared-memory fd on linux via
// memfd_create (no filesystem name, no unlink needed).
func shmCreateFD(name string, total int) (int, error) {
    fd, err := unix.MemfdCreate(name, 0)
    if err != nil {
        return 0, fmt.Errorf("memfd_create %s: %w", name, err)
    }
    if err := unix.Ftruncate(fd, int64(total)); err != nil {
        unix.Close(fd)
        return 0, fmt.Errorf("ftruncate: %w", err)
    }
    return fd, nil
}
