//go:build darwin || linux

package hardware

import (
    "fmt"
    "os"

    "golang.org/x/sys/unix"
)

func mmapRouteSnapshot(file *os.File) ([]byte, error) {
    return mmapRouteSnapshotUnix(file)
}

func mmapRouteSnapshotUnix(file *os.File) ([]byte, error) {
    info, err := file.Stat()
    if err != nil {
        return nil, fmt.Errorf("stat route snapshot: %w", err)
    }
    if info.Size() < routeSnapshotSize {
        return nil, fmt.Errorf("route snapshot size %d below %d", info.Size(), routeSnapshotSize)
    }
    mapped, err := unix.Mmap(int(file.Fd()), 0, routeSnapshotSize, unix.PROT_READ, unix.MAP_SHARED)
    if err != nil {
        return nil, fmt.Errorf("mmap route snapshot: %w", err)
    }
    return mapped, nil
}

func unmapRouteSnapshot(mapped []byte) error {
    return unix.Munmap(mapped)
}
