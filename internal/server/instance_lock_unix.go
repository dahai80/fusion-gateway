//go:build darwin || linux

package server

import "syscall"

// processAlive reports whether pid currently names a live process (signal-0
// probe). Permission denial (EPERM) also proves liveness — a process we may
// not signal still exists.
func processAlive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || err == syscall.EPERM
}
