//go:build windows

package server

// processAlive: windows has no signal-0 probe via syscall — report alive
// (skip the stale-lock warning; lock hygiene is not worth a platform probe).
func processAlive(pid int) bool {
	return true
}
