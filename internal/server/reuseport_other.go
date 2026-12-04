//go:build !unix

package server

import (
    "context"
    "net"
)

// listenReusePort fallback for platforms without SO_REUSEPORT in x/sys/unix
// (GOOS=windows release cross-builds). reuse_port stays an opt-in flag, so a
// plain bind surfaces as a bind error only when an operator enables it on an
// unsupported platform (#776).
func listenReusePort(addr string) (net.Listener, error) {
    var lc net.ListenConfig
    return lc.Listen(context.Background(), "tcp", addr)
}
