package hardware

import (
    _ "embed"
    "encoding/binary"
    "errors"
    "math"
    "os"
    "os/exec"
    "path/filepath"
    "runtime"
    "strings"
    "testing"
    "time"

    "golang.org/x/sys/unix"
)

const (
    routeFixtureMonotonicNS     = uint64(123456789)
    routeFixtureWaitingQueueLen = uint64(1<<32 + 9)
)

// Generated from fusion_mlx/routes_internal/route_snapshot.py using its actual
// _STRUCT.pack and _SNAPSHOT_SIZE; do not replace with manual offsets. The
// fixture retains waiting_queue_len = 2**32 + 9 to cover the uint64 ABI.
//
//go:embed testdata/route_snapshot_v1.bin
var routeProducerFixture []byte

func routeFixtureBytes(seq uint64, monotonicNS uint64) []byte {
    buf := append([]byte(nil), routeProducerFixture...)
    binary.LittleEndian.PutUint64(buf[8:16], seq)
    binary.LittleEndian.PutUint64(buf[16:24], monotonicNS)
    return buf
}

func writeRouteFixture(t *testing.T, buf []byte) string {
    t.Helper()
    path := filepath.Join(t.TempDir(), "route.bin")
    if err := os.WriteFile(path, buf, 0o600); err != nil {
        t.Fatal(err)
    }
    return path
}

func openRouteFixture(t *testing.T, buf []byte) *RouteShmReader {
    t.Helper()
    reader, err := OpenRouteShmReader(writeRouteFixture(t, buf))
    if err != nil {
        t.Fatalf("open snapshot: %v", err)
    }
    t.Cleanup(func() { reader.Close() })
    return reader
}

func Test845RouteShmReadsExactBinaryLayout(t *testing.T) {
    buf := routeFixtureBytes(2, routeFixtureMonotonicNS)
    if binary.LittleEndian.Uint64(buf[28:36]) != 1<<40 ||
        math.Float64frombits(binary.LittleEndian.Uint64(buf[36:44])) != 0.75 ||
        binary.LittleEndian.Uint64(buf[44:52]) != 96 ||
        binary.LittleEndian.Uint64(buf[52:60]) != 1<<30 ||
        binary.LittleEndian.Uint32(buf[60:64]) != 7 ||
        binary.LittleEndian.Uint32(buf[64:68]) != 32 ||
        binary.LittleEndian.Uint64(buf[68:76]) != routeFixtureWaitingQueueLen ||
        binary.LittleEndian.Uint64(buf[76:84]) != 8192 ||
        math.Float64frombits(binary.LittleEndian.Uint64(buf[84:92])) != 1 ||
        math.Float64frombits(binary.LittleEndian.Uint64(buf[92:100])) != 2 {
        t.Fatal("fixture no longer matches the producer =IIQQIQdQQIIQQdd layout")
    }
    reader := openRouteFixture(t, buf)
    snap, err := reader.ReadSnapshot()
    if err != nil {
        t.Fatalf("read snapshot: %v", err)
    }
    if snap.Seq != 2 || snap.MonotonicNS != routeFixtureMonotonicNS ||
        snap.PressureLevel != 2 || snap.HeadroomBytes != 1<<40 ||
        snap.PrefixCacheHitRatio != 0.75 || snap.KVHotBlocksFree != 96 ||
        snap.KVColdTierBytes != 1<<30 || snap.RunningBatch != 7 ||
        snap.MaxBatch != 32 || snap.WaitingQueueLen != routeFixtureWaitingQueueLen ||
        snap.QueuedPromptTokens != 8192 || snap.HOLWaitP50MS != 1 || snap.HOLWaitP95MS != 2 {
        t.Fatalf("snapshot fields do not match frozen layout: %+v", snap)
    }
}

func Test845RouteShmRejectsUnknownHeader(t *testing.T) {
    for name, mutate := range map[string]func([]byte){
        "magic":   func(buf []byte) { binary.LittleEndian.PutUint32(buf[0:4], 0x12345678) },
        "version": func(buf []byte) { binary.LittleEndian.PutUint32(buf[4:8], 2) },
    } {
        t.Run(name, func(t *testing.T) {
            buf := routeFixtureBytes(2, routeFixtureMonotonicNS)
            mutate(buf)
            reader := openRouteFixture(t, buf)
            if _, err := reader.ReadSnapshot(); err == nil {
                t.Fatal("unknown snapshot header must reject rather than reinterpret")
            }
        })
    }
}

func Test845RouteShmRejectsOddAndChangedSequence(t *testing.T) {
    odd := openRouteFixture(t, routeFixtureBytes(3, routeFixtureMonotonicNS))
    if _, err := odd.ReadSnapshot(); err == nil || !strings.Contains(err.Error(), "8") {
        t.Fatalf("odd sequence must exhaust eight retries: %v", err)
    }

    path := writeRouteFixture(t, routeFixtureBytes(2, routeFixtureMonotonicNS))
    file, err := os.OpenFile(path, os.O_RDWR, 0)
    if err != nil {
        t.Fatal(err)
    }
    mapped, err := unix.Mmap(int(file.Fd()), 0, 128, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
    if err != nil {
        file.Close()
        t.Fatal(err)
    }
    binary.LittleEndian.PutUint64(mapped[8:16], 1)
    if err := unix.Msync(mapped, unix.MS_SYNC); err != nil {
        t.Fatal(err)
    }
    reader, err := OpenRouteShmReader(path)
    if err != nil {
        t.Fatal(err)
    }
    t.Cleanup(func() { reader.Close() })
    if _, err := reader.ReadSnapshot(); err == nil || !strings.Contains(err.Error(), "8") {
        t.Fatal(err)
    }
    if err := file.Close(); err != nil {
        t.Fatal(err)
    }
}

func Test845RouteShmRejectsShortAndClosedMapping(t *testing.T) {
    if _, err := OpenRouteShmReader(writeRouteFixture(t, make([]byte, 99))); err == nil {
        t.Fatal("short snapshot must reject")
    }
    reader := openRouteFixture(t, routeFixtureBytes(2, routeFixtureMonotonicNS))
    if err := reader.Close(); err != nil {
        t.Fatal(err)
    }
    if _, err := reader.ReadSnapshot(); err == nil {
        t.Fatal("read after close must fail")
    }
}

func Test845RouteShmAcceptsPublisherWithoutEnginePool(t *testing.T) {
    buf := routeFixtureBytes(2, monotonicRouteClockNS())
    binary.LittleEndian.PutUint32(buf[60:64], 0)
    binary.LittleEndian.PutUint32(buf[64:68], 0)
    reader := openRouteFixture(t, buf)
    snapshot, err := reader.ReadSnapshot()
    if err != nil {
        t.Fatalf("upstream EMPTY_SNAPSHOT max_batch=0 must remain valid: %v", err)
    }
    if snapshot.MaxBatch != 0 || snapshot.RunningBatch != 0 {
        t.Fatalf("unexpected idle batch state: %+v", snapshot)
    }
}

func Test845RouteShmRejectsInvalidFieldValues(t *testing.T) {
    tests := map[string]func([]byte){
        "zero_sequence": func(buf []byte) {
            binary.LittleEndian.PutUint64(buf[8:16], 0)
        },
        "zero_timestamp": func(buf []byte) {
            binary.LittleEndian.PutUint64(buf[16:24], 0)
        },
        "pressure": func(buf []byte) {
            binary.LittleEndian.PutUint32(buf[24:28], 3)
        },
        "nan_prefix_ratio": func(buf []byte) {
            binary.LittleEndian.PutUint64(buf[36:44], math.Float64bits(math.NaN()))
        },
        "infinite_prefix_ratio": func(buf []byte) {
            binary.LittleEndian.PutUint64(buf[36:44], math.Float64bits(math.Inf(1)))
        },
        "prefix_ratio_above_one": func(buf []byte) {
            binary.LittleEndian.PutUint64(buf[36:44], math.Float64bits(1.01))
        },
        "running_exceeds_max": func(buf []byte) {
            binary.LittleEndian.PutUint32(buf[64:68], 3)
        },
        "nan_hol_p50": func(buf []byte) {
            binary.LittleEndian.PutUint64(buf[84:92], math.Float64bits(math.NaN()))
        },
        "negative_hol_p95": func(buf []byte) {
            binary.LittleEndian.PutUint64(buf[92:100], math.Float64bits(-1))
        },
        "infinite_hol_p95": func(buf []byte) {
            binary.LittleEndian.PutUint64(buf[92:100], math.Float64bits(math.Inf(1)))
        },
        "reversed_hol_quantiles": func(buf []byte) {
            binary.LittleEndian.PutUint64(buf[92:100], math.Float64bits(0.5))
        },
    }
    for name, mutate := range tests {
        t.Run(name, func(t *testing.T) {
            buf := routeFixtureBytes(2, monotonicRouteClockNS())
            mutate(buf)
            reader := openRouteFixture(t, buf)
            if _, err := reader.ReadSnapshot(); err == nil {
                t.Fatal("invalid field must be rejected rather than used as healthy evidence")
            }
        })
    }
}

func Test845RouteShmWriterHelper(t *testing.T) {
    path := os.Getenv("FG845_WRITER_PATH")
    if path == "" {
        return
    }
    file, err := os.OpenFile(path, os.O_RDWR, 0)
    if err != nil {
        t.Fatal(err)
    }
    defer file.Close()
    mapped, err := unix.Mmap(int(file.Fd()), 0, 128, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
    if err != nil {
        t.Fatal(err)
    }
    defer unix.Munmap(mapped)
    for i := 0; i < 20000; i++ {
        binary.LittleEndian.PutUint64(mapped[8:16], uint64(4+2*i))
        runtime.Gosched()
        binary.LittleEndian.PutUint64(mapped[16:24], monotonicRouteClockNS())
        binary.LittleEndian.PutUint32(mapped[24:28], uint32(i%3))
    }
}

func Test845RouteShmRealSharedFileHandlesConcurrentPublisher(t *testing.T) {
    if os.Getenv("FG845_WRITER_PATH") != "" {
        t.Skip("writer helper process")
    }
    path := writeRouteFixture(t, routeFixtureBytes(2, monotonicRouteClockNS()))
    reader, err := OpenRouteShmReader(path)
    if err != nil {
        t.Fatal(err)
    }
    defer reader.Close()
    command := exec.Command(os.Args[0], "-test.run=^Test845RouteShmWriterHelper$")
    command.Env = append(os.Environ(), "FG845_WRITER_PATH="+path)
    if err := command.Start(); err != nil {
        t.Fatal(err)
    }
    done := make(chan error, 1)
    go func() { done <- command.Wait() }()
    validReads := 0
    tornReads := 0
    for {
        snapshot, readErr := reader.ReadSnapshot()
        switch {
        case readErr == nil:
            validReads++
            if snapshot.Seq&1 != 0 || snapshot.PressureLevel > 2 {
                command.Process.Kill()
                <-done
                t.Fatalf("invalid snapshot accepted during publisher write: %+v", snapshot)
            }
        case errors.Is(readErr, ErrRouteSnapshotTorn):
            tornReads++
        default:
            command.Process.Kill()
            <-done
            t.Fatalf("unexpected concurrent publisher read failure: %v", readErr)
        }
        select {
        case err := <-done:
            if err != nil {
                t.Fatalf("real shared-file writer failed: %v", err)
            }
            if validReads == 0 {
                t.Fatal("no stable shared-file snapshot was read")
            }
            t.Logf("concurrent publisher reads: valid=%d torn=%d", validReads, tornReads)
            return
        default:
        }
    }
}

func Test845RouteSnapshotMapsAllPublishedFields(t *testing.T) {
    reader := openRouteFixture(t, routeFixtureBytes(2, routeFixtureMonotonicNS))
    snap, err := reader.ReadSnapshot()
    if err != nil {
        t.Fatal(err)
    }
    m := HardwareMetrics{MLXActiveMemory: 4096, MLXModelsLoaded: 1, MLXTrainingActive: true}
    snap.ApplyTo(&m)
    if m.MLXMemoryPressureLevel != 2 || m.MLXHeadroomBytes != 1<<40 ||
        m.MLXPrefixHitRate != 0.75 || m.MLXKVHotBlocksFree != 96 ||
        m.MLXKVColdTierBytes != 1<<30 || m.MLXRunningBatch != 7 ||
        m.MLXMaxBatch != 32 || m.MLXRequestsWaiting != int(routeFixtureWaitingQueueLen) ||
        m.MLXInferenceQueueDepth != int(routeFixtureWaitingQueueLen) || m.MLXQueuedPromptTokens != 8192 ||
        m.MLXHeadOfLineWaitMS != 2 || m.MLXHeadOfLineWaitP50MS != 1 ||
        m.MLXHeadOfLineWaitP95MS != 2 {
        t.Fatalf("published fields not mapped: %+v", m)
    }
    if m.MLXActiveMemory != 4096 || m.MLXModelsLoaded != 1 || !m.MLXTrainingActive {
        t.Fatalf("snapshot must not fabricate fields it does not publish: %+v", m)
    }
}

func Test845RouteSnapshotUsesPublisherMonotonicClock(t *testing.T) {
    snap := &RouteSnapshot{MonotonicNS: monotonicRouteClockNS()}
    if snapshotAge(snap) > 10*time.Millisecond {
        t.Fatalf("fresh publisher timestamp considered stale: %s", snapshotAge(snap))
    }
    snap.MonotonicNS -= 250 * uint64(time.Millisecond)
    if snapshotAge(snap) < 250*time.Millisecond {
        t.Fatalf("old publisher timestamp not detected: %s", snapshotAge(snap))
    }
}
