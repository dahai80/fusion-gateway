//go:build unix

package server

import (
    "context"
    "net"
    "syscall"

    "golang.org/x/sys/unix"
)

// listenReusePort binds addr with SO_REUSEPORT so two gateway processes can
// hold the same port simultaneously (#776 blue-green restart): the handover
// instance binds while the old process still serves; after the old listener
// closes, the kernel hands its queued connections to the survivor.
func listenReusePort(addr string) (net.Listener, error) {
    var lc net.ListenConfig
    lc.Control = func(network, address string, c syscall.RawConn) error {
        var opErr error
        err := c.Control(func(fd uintptr) {
            opErr = unix.SetsockoptInt(int(fd), syscall.SOL_SOCKET, unix.SO_REUSEPORT, 1)
        })
        if err != nil {
            return err
        }
        return opErr
    }
    return lc.Listen(context.Background(), "tcp", addr)
}
