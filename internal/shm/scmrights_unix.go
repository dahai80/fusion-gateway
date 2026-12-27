//go:build unix

package shm

import (
    "fmt"
    "time"
    "unsafe"

    "golang.org/x/sys/unix"
)

func ptrAt(a *Arena, ring, off int) *uint64 {
    return (*uint64)(unsafe.Pointer(&a.base[a.offsets[ring]+off]))
}

func sleepMS(ms int) {
    time.Sleep(time.Duration(ms) * time.Millisecond)
}

// parseUnixRights extracts received fds from SCM_RIGHTS ancillary data.
func parseUnixRights(oob []byte) ([]int, error) {
    msgs, err := unix.ParseSocketControlMessage(oob)
    if err != nil {
        return nil, err
    }
    var fds []int
    for _, m := range msgs {
        got, err := unix.ParseUnixRights(&m)
        if err != nil {
            return nil, err
        }
        fds = append(fds, got...)
    }
    if len(fds) == 0 {
        return nil, fmt.Errorf("no fds in ancillary data")
    }
    return fds, nil
}

func closeFD(fd int) {
    _ = unix.Close(fd)
}
