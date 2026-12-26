//go:build !darwin

package media

import "fmt"

// loadLibrary is a stub on non-darwin platforms: the fusion-shm media
// plane is macOS-only (osagent-optim-1226.md §4).
func loadLibrary(path string) error {
	return fmt.Errorf("fusion-shm media plane is macOS-only")
}
