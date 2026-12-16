package hardware

import (
    "encoding/binary"
    "errors"
    "fmt"
    "math"
    "os"
    "sync"
    "time"
)

const (
    routeSnapshotMagic   = uint32(0x464D5253)
    routeSnapshotVersion = uint32(1)
    routeSnapshotSize    = 128
    routeSeqLockRetries  = 8
)

var (
    ErrRouteSnapshotTorn = errors.New("route snapshot remained torn after 8 retries")
    monotonicRouteClockNS = systemMonotonicRouteClockNS
)

func validateRouteSnapshot(s *RouteSnapshot) error {
    if s.Seq == 0 {
        return fmt.Errorf("route snapshot sequence must be positive")
    }
    if s.MonotonicNS == 0 {
        return fmt.Errorf("route snapshot timestamp must be positive")
    }
    if s.PressureLevel > 2 {
        return fmt.Errorf("route snapshot pressure level %d is invalid", s.PressureLevel)
    }
    if math.IsNaN(s.PrefixCacheHitRatio) || math.IsInf(s.PrefixCacheHitRatio, 0) ||
        s.PrefixCacheHitRatio < 0 || s.PrefixCacheHitRatio > 1 {
        return fmt.Errorf("route snapshot prefix hit ratio %v is invalid", s.PrefixCacheHitRatio)
    }
    if s.RunningBatch > s.MaxBatch {
        return fmt.Errorf("route snapshot batch %d/%d is invalid", s.RunningBatch, s.MaxBatch)
    }
    if math.IsNaN(s.HOLWaitP50MS) || math.IsInf(s.HOLWaitP50MS, 0) || s.HOLWaitP50MS < 0 {
        return fmt.Errorf("route snapshot HOL wait p50 %v is invalid", s.HOLWaitP50MS)
    }
    if math.IsNaN(s.HOLWaitP95MS) || math.IsInf(s.HOLWaitP95MS, 0) || s.HOLWaitP95MS < 0 {
        return fmt.Errorf("route snapshot HOL wait p95 %v is invalid", s.HOLWaitP95MS)
    }
    if s.HOLWaitP50MS > s.HOLWaitP95MS {
        return fmt.Errorf("route snapshot HOL wait p50 %v exceeds p95 %v", s.HOLWaitP50MS, s.HOLWaitP95MS)
    }
    return nil
}

type RouteSnapshot struct {
    Seq                 uint64
    MonotonicNS         uint64
    PressureLevel       uint32
    HeadroomBytes       uint64
    PrefixCacheHitRatio float64
    KVHotBlocksFree     uint64
    KVColdTierBytes     uint64
    RunningBatch        uint32
    MaxBatch            uint32
    WaitingQueueLen     uint64
    QueuedPromptTokens  uint64
    HOLWaitP50MS        float64
    HOLWaitP95MS        float64
}

type RouteShmReader struct {
    mu     sync.Mutex
    file   *os.File
    mapped []byte
    closed bool
}

func OpenRouteShmReader(path string) (*RouteShmReader, error) {
    file, err := os.Open(path)
    if err != nil {
        return nil, fmt.Errorf("open route snapshot: %w", err)
    }
    mapped, err := mmapRouteSnapshot(file)
    if err != nil {
        file.Close()
        return nil, err
    }
    return &RouteShmReader{file: file, mapped: mapped}, nil
}

func (r *RouteShmReader) ReadSnapshot() (*RouteSnapshot, error) {
    r.mu.Lock()
    defer r.mu.Unlock()
    if r.closed || r.mapped == nil {
        return nil, errors.New("route snapshot reader closed")
    }
    for attempt := 0; attempt < routeSeqLockRetries; attempt++ {
        seqBefore := binary.LittleEndian.Uint64(r.mapped[8:16])
        if seqBefore&1 != 0 {
            continue
        }
        var copied [routeSnapshotSize]byte
        copy(copied[:], r.mapped)
        seqAfter := binary.LittleEndian.Uint64(r.mapped[8:16])
        if seqBefore != seqAfter || seqAfter&1 != 0 {
            continue
        }
        if binary.LittleEndian.Uint32(copied[0:4]) != routeSnapshotMagic {
            return nil, fmt.Errorf("route snapshot magic mismatch")
        }
        if binary.LittleEndian.Uint32(copied[4:8]) != routeSnapshotVersion {
            return nil, fmt.Errorf("route snapshot version mismatch")
        }
        snapshot := decodeRouteSnapshot(copied[:])
        if err := validateRouteSnapshot(snapshot); err != nil {
            return nil, err
        }
        return snapshot, nil
    }
    return nil, ErrRouteSnapshotTorn
}

func decodeRouteSnapshot(buf []byte) *RouteSnapshot {
    return &RouteSnapshot{
        Seq:                 binary.LittleEndian.Uint64(buf[8:16]),
        MonotonicNS:         binary.LittleEndian.Uint64(buf[16:24]),
        PressureLevel:       binary.LittleEndian.Uint32(buf[24:28]),
        HeadroomBytes:       binary.LittleEndian.Uint64(buf[28:36]),
        PrefixCacheHitRatio: math.Float64frombits(binary.LittleEndian.Uint64(buf[36:44])),
        KVHotBlocksFree:     binary.LittleEndian.Uint64(buf[44:52]),
        KVColdTierBytes:     binary.LittleEndian.Uint64(buf[52:60]),
        RunningBatch:        binary.LittleEndian.Uint32(buf[60:64]),
        MaxBatch:            binary.LittleEndian.Uint32(buf[64:68]),
        WaitingQueueLen:     binary.LittleEndian.Uint64(buf[68:76]),
        QueuedPromptTokens:  binary.LittleEndian.Uint64(buf[76:84]),
        HOLWaitP50MS:        math.Float64frombits(binary.LittleEndian.Uint64(buf[84:92])),
        HOLWaitP95MS:        math.Float64frombits(binary.LittleEndian.Uint64(buf[92:100])),
    }
}

func (r *RouteShmReader) Close() error {
    r.mu.Lock()
    defer r.mu.Unlock()
    if r.closed {
        return nil
    }
    r.closed = true
    mapErr := unmapRouteSnapshot(r.mapped)
    r.mapped = nil
    fileErr := r.file.Close()
    r.file = nil
    return errors.Join(mapErr, fileErr)
}

func (s *RouteSnapshot) ApplyTo(m *HardwareMetrics) {
    m.MLXMemoryPressureLevel = int(s.PressureLevel)
    m.MLXHeadroomBytes = s.HeadroomBytes
    m.MLXPrefixHitRate = s.PrefixCacheHitRatio
    m.MLXKVHotBlocksFree = s.KVHotBlocksFree
    m.MLXKVColdTierBytes = s.KVColdTierBytes
    m.MLXRunningBatch = int(s.RunningBatch)
    m.MLXMaxBatch = int(s.MaxBatch)
    m.MLXRequestsWaiting = int(s.WaitingQueueLen)
    m.MLXInferenceQueueDepth = int(s.WaitingQueueLen)
    m.MLXQueuedPromptTokens = s.QueuedPromptTokens
    m.MLXHeadOfLineWaitMS = s.HOLWaitP95MS
    m.MLXHeadOfLineWaitP50MS = s.HOLWaitP50MS
    m.MLXHeadOfLineWaitP95MS = s.HOLWaitP95MS
    m.TelemetrySource = TelemetrySourceSHM
}

func snapshotAge(snap *RouteSnapshot) time.Duration {
    now := monotonicRouteClockNS()
    if now == 0 || snap.MonotonicNS == 0 || snap.MonotonicNS > now {
        return -1
    }
    return time.Duration(now - snap.MonotonicNS)
}
