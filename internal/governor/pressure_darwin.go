//go:build darwin

package governor

import (
    "golang.org/x/sys/unix"
)

// kernelPressureLevel reads kern.memorystatus_vm_pressure_level
// (1=normal .. 4=fatal). Returns 0 on failure — "no opinion" — so every
// consumer treats 0 as absent.
func kernelPressureLevel() int {
    val, err := unix.SysctlUint32("kern.memorystatus_vm_pressure_level")
    if err != nil {
        return 0
    }
    return int(val)
}
