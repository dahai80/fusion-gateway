//go:build !darwin && !linux

package hardware

import (
    "fmt"
    "os"
)

func mmapRouteSnapshot(file *os.File) ([]byte, error) {
    return nil, fmt.Errorf("route snapshot mmap is unsupported on this platform")
}

func unmapRouteSnapshot(mapped []byte) error {
    return nil
}

func systemMonotonicRouteClockNS() uint64 {
    return 0
}
