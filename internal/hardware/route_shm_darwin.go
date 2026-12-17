//go:build darwin

package hardware

import "golang.org/x/sys/unix"

func systemMonotonicRouteClockNS() uint64 {
    var ts unix.Timespec
    if err := unix.ClockGettime(unix.CLOCK_UPTIME_RAW, &ts); err != nil {
        return 0
    }
    return uint64(ts.Sec)*uint64(1e9) + uint64(ts.Nsec)
}
