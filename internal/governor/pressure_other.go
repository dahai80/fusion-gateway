//go:build !darwin

package governor

// kernelPressureLevel is darwin-only; other platforms return 0 ("no
// opinion") and the governor leans on memory/swap/engine gauges.
func kernelPressureLevel() int { return 0 }
