package hardware

import (
    "context"
    "errors"
    "net"
    "net/http"
    "net/http/httptest"
    "os"
    "path/filepath"
    "strings"
    "sync"
    "sync/atomic"
    "testing"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/lifecycle"
)

type routeTelemetryReadCloser struct {
    *strings.Reader
}

func (r *routeTelemetryReadCloser) Close() error { return nil }

func new845TelemetryCollector(t *testing.T, snapshotPath, socketPath string, metricsBody string) (*Collector, *atomic.Int64) {
    t.Helper()
    calls := &atomic.Int64{}
    previous := mlxHTTPDoFn
    mlxHTTPDoFn = func(req *http.Request) (*http.Response, error) {
        calls.Add(1)
        return &http.Response{StatusCode: http.StatusOK, Body: &routeTelemetryReadCloser{strings.NewReader(metricsBody)}, Header: make(http.Header)}, nil
    }
    t.Cleanup(func() { mlxHTTPDoFn = previous })
    cfg := &config.HardwareConfig{}
    cfg.Enabled = true
    cfg.MLXMetrics.Enabled = true
    collector := NewCollector(cfg)
    if socketPath == "" {
        socketPath = "/tmp/fge845-disabled-" + time.Now().Format("150405.000000") + ".sock"
    }
    if err := collector.ConfigureRouteTelemetry(config.RouteTelemetryConfig{SHMEnabled: true, StaleMS: 250}, snapshotPath, socketPath); err != nil {
        t.Fatal(err)
    }
    t.Cleanup(collector.Stop)
    return collector, calls
}

func Test845CollectorUsesFreshSnapshotWithoutHTTP(t *testing.T) {
    path := writeRouteFixture(t, routeFixtureBytes(2, monotonicRouteClockNS()))
    collector, calls := new845TelemetryCollector(t, path, "", "")
    collector.SetLatestForTest(HardwareMetrics{UsedMemory: 4096, MLXModelsLoaded: 3, MLXTrainingActive: true})
    collector.RefreshRouteTelemetry("initial_poll")
    got := collector.Latest()
    if got.TelemetrySource != TelemetrySourceSHM || got.MLXMemoryPressureLevel != 2 ||
        got.MLXHeadroomBytes != 1<<40 || got.MLXRunningBatch != 7 || got.MLXMaxBatch != 32 ||
        got.MLXKVColdTierBytes != 1<<30 || got.MLXHeadOfLineWaitP50MS != 1 || got.MLXHeadOfLineWaitP95MS != 2 {
        t.Fatalf("fresh snapshot not mapped: %+v", got)
    }
    if got.UsedMemory != 4096 || got.MLXModelsLoaded != 3 || !got.MLXTrainingActive {
        t.Fatalf("snapshot must retain host and non-published HTTP fields: %+v", got)
    }
    if calls.Load() != 0 {
        t.Fatalf("fresh snapshot must not fetch HTTP: %d", calls.Load())
    }
}

func Test845CollectorTickMergesFreshSHMAndCurrentHostState(t *testing.T) {
    path := writeRouteFixture(t, routeFixtureBytes(2, monotonicRouteClockNS()))
    collector, calls := new845TelemetryCollector(t, path, "", "")
    collector.SetLatestForTest(HardwareMetrics{UsedMemory: 1024, MLXModelsLoaded: 3, MLXTrainingActive: true})
    previousGopsutil := collectGopsutilFn
    collectGopsutilFn = func(c *Collector, m *HardwareMetrics) error {
        m.UsedMemory = 8192
        m.MemoryUsedRatio = 0.5
        return nil
    }
    t.Cleanup(func() { collectGopsutilFn = previousGopsutil })
    collector.cfg.Gopsutil.Enabled = true
    collector.RefreshRouteTelemetry("kv_eviction")
    collector.collect()
    got := collector.Latest()
    if got.UsedMemory != 8192 || got.MemoryUsedRatio != 0.5 {
        t.Fatalf("host poll not applied: %+v", got)
    }
    if got.TelemetrySource != TelemetrySourceSHM || got.MLXMemoryPressureLevel != 2 || got.MLXHeadroomBytes != 1<<40 {
        t.Fatalf("host poll discarded fresh SHM state: %+v", got)
    }
    if got.MLXModelsLoaded != 3 || !got.MLXTrainingActive {
        t.Fatalf("host poll fabricated or dropped HTTP-only fields: %+v", got)
    }
    if calls.Load() != 0 {
        t.Fatalf("SHM tick should not fetch HTTP: %d", calls.Load())
    }
}

func Test845CollectorTickPreservesCurrentCollectionErrorAndTime(t *testing.T) {
    path := writeRouteFixture(t, routeFixtureBytes(2, monotonicRouteClockNS()))
    collector, _ := new845TelemetryCollector(t, path, "", "")
    collector.SetLatestForTest(HardwareMetrics{
        CollectionError: errors.New("stale error"),
        CollectTime: time.Unix(1, 0),
    })
    previousGopsutil := collectGopsutilFn
    collectGopsutilFn = func(c *Collector, m *HardwareMetrics) error {
        return errors.New("current memory failure")
    }
    t.Cleanup(func() { collectGopsutilFn = previousGopsutil })
    collector.cfg.Gopsutil.Enabled = true
    collector.collect()
    got := collector.Latest()
    if got.CollectionError == nil || !strings.Contains(got.CollectionError.Error(), "current memory failure") {
        t.Fatalf("current host collection error lost: %+v", got)
    }
    if got.CollectTime.Before(time.Now().Add(-time.Minute)) {
        t.Fatalf("current collection timestamp lost: %s", got.CollectTime)
    }
}

func Test845CollectorStaleSnapshotFallsBackWithoutRetainingOldSignals(t *testing.T) {
    path := writeRouteFixture(t, routeFixtureBytes(2, monotonicRouteClockNS()-uint64(time.Second)))
    metrics := "fusion_mlx_models_loaded 2\nfusion_mlx_memory_pressure_level{level=\"elevated\"} 1\nfusion_mlx_metal_wired_bytes 2048\n"
    collector, calls := new845TelemetryCollector(t, path, "", metrics)
    collector.SetLatestForTest(HardwareMetrics{
        UsedMemory: 8192, SwapUsed: 64, GPURendererUtilization: 0.25,
        MLXHeadroomBytes: 1 << 40, MLXKVColdTierBytes: 1 << 30, MLXRunningBatch: 7,
        MLXMaxBatch: 32, MLXQueuedPromptTokens: 8192, MLXHeadOfLineWaitP50MS: 1,
        MLXHeadOfLineWaitP95MS: 2, MLXPrefixHitRate: 0.75,
    })
    collector.RefreshRouteTelemetry("pressure_level_change")
    got := collector.Latest()
    if got.TelemetrySource != TelemetrySourceStaleFallback || calls.Load() != 1 {
        t.Fatalf("stale snapshot did not fall back: %+v calls=%d", got, calls.Load())
    }
    if got.UsedMemory != 8192 || got.SwapUsed != 64 || got.GPURendererUtilization != 0.25 ||
        got.MLXModelsLoaded != 2 || got.MLXMemoryPressureLevel != 1 || got.MLXMetalWiredBytes != 2048 {
        t.Fatalf("HTTP fallback lost host or real MLX data: %+v", got)
    }
    if got.MLXHeadroomBytes != 0 || got.MLXKVColdTierBytes != 0 || got.MLXRunningBatch != 0 ||
        got.MLXMaxBatch != 0 || got.MLXQueuedPromptTokens != 0 || got.MLXHeadOfLineWaitP50MS != 0 ||
        got.MLXHeadOfLineWaitP95MS != 0 || got.MLXPrefixHitRate != 0 {
        t.Fatalf("stale SHM-only fields retained or invented: %+v", got)
    }
}

func Test845CollectorStaleSnapshotUsesRealHTTPFallback(t *testing.T) {
    path := writeRouteFixture(t, routeFixtureBytes(2, monotonicRouteClockNS()-uint64(time.Second)))
    server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        if r.URL.Path != "/metrics" {
            http.NotFound(w, r)
            return
        }
        _, _ = w.Write([]byte("fusion_mlx_models_loaded 4\nfusion_mlx_memory_pressure_level{level=\"critical\"} 1\n"))
    }))
    defer server.Close()
    previousURL := mlxMetricsURL
    mlxMetricsURL = server.URL + "/metrics"
    t.Cleanup(func() { mlxMetricsURL = previousURL })
    previousDo := mlxHTTPDoFn
    mlxHTTPDoFn = http.DefaultClient.Do
    t.Cleanup(func() { mlxHTTPDoFn = previousDo })
    cfg := &config.HardwareConfig{}
    cfg.Enabled = true
    cfg.MLXMetrics.Enabled = true
    collector := NewCollector(cfg)
    socketPath := "/tmp/fge845-http-fallback.sock"
    if err := collector.ConfigureRouteTelemetry(config.RouteTelemetryConfig{SHMEnabled: true, StaleMS: 250}, path, socketPath); err != nil {
        t.Fatal(err)
    }
    t.Cleanup(collector.Stop)
    collector.RefreshRouteTelemetry("pressure_level_change")
    got := collector.Latest()
    if got.TelemetrySource != TelemetrySourceStaleFallback || got.MLXModelsLoaded != 4 || got.MLXMemoryPressureLevel != 2 {
        t.Fatalf("real HTTP fallback failed: %+v", got)
    }
}

func Test845CollectorReopensRecreatedPublisher(t *testing.T) {
    path := filepath.Join(t.TempDir(), "route.bin")
    collector, _ := new845TelemetryCollector(t, path, "", "")
    collector.SetLatestForTest(HardwareMetrics{MLXHeadroomBytes: 123})
    collector.RefreshRouteTelemetry("initial_poll")
    if got := collector.Latest(); got.TelemetrySource != TelemetrySourceHTTP || got.MLXHeadroomBytes != 0 {
        t.Fatalf("missing snapshot must clear SHM state: %+v", got)
    }
    if err := os.WriteFile(path, routeFixtureBytes(2, monotonicRouteClockNS()), 0o600); err != nil {
        t.Fatal(err)
    }
    collector.RefreshRouteTelemetry("publisher_ready")
    if got := collector.Latest(); got.TelemetrySource != TelemetrySourceSHM || got.MLXHeadroomBytes != 1<<40 {
        t.Fatalf("recreated publisher not opened: %+v", got)
    }
    if err := os.Remove(path); err != nil {
        t.Fatal(err)
    }
    deadline := time.Now().Add(time.Second)
    for collector.Latest().TelemetrySource != TelemetrySourceStaleFallback && time.Now().Before(deadline) {
        collector.RefreshRouteTelemetry("publisher_replaced")
        time.Sleep(time.Millisecond)
    }
    if got := collector.Latest(); got.TelemetrySource != TelemetrySourceStaleFallback {
        t.Fatalf("unlinked stale snapshot did not fall back: %+v", got)
    }
    if err := os.WriteFile(path, routeFixtureBytes(4, monotonicRouteClockNS()), 0o600); err != nil {
        t.Fatal(err)
    }
    collector.RefreshRouteTelemetry("publisher_ready")
    if got := collector.Latest(); got.TelemetrySource != TelemetrySourceSHM {
        t.Fatalf("replacement snapshot not reopened: %+v", got)
    }
}

func Test845CollectorEventRefreshesSharedRoutingStateAndStops(t *testing.T) {
    socketPath := "/tmp/fge845" + time.Now().Format("150405.000000") + ".sock"
    listener, err := net.Listen("unix", socketPath)
    if err != nil {
        t.Fatal(err)
    }
    defer listener.Close()
    path := writeRouteFixture(t, routeFixtureBytes(2, monotonicRouteClockNS()))
    collector, _ := new845TelemetryCollector(t, path, socketPath, "")
    collector.Start(context.Background())
    defer collector.Stop()
    conn, err := listener.Accept()
    if err != nil {
        t.Fatal(err)
    }
    defer conn.Close()
    if _, err := conn.Write([]byte("{\"event\":\"model_reload\"}\n")); err != nil {
        t.Fatal(err)
    }
    deadline := time.Now().Add(time.Second)
    for time.Now().Before(deadline) {
        if collector.Latest().TelemetrySource == TelemetrySourceSHM {
            break
        }
        time.Sleep(time.Millisecond)
    }
    if got := collector.Latest(); got.TelemetrySource != TelemetrySourceSHM || got.MLXMemoryPressureLevel != 2 {
        t.Fatalf("UDS transition not published to shared routing state: %+v", got)
    }
    done := make(chan struct{})
    go func() {
        collector.Stop()
        close(done)
    }()
    select {
    case <-done:
    case <-time.After(time.Second):
        t.Fatal("collector did not join event listener during Stop")
    }
}

func Test845CollectorStopDoesNotHoldTelemetryMutexWhileJoining(t *testing.T) {
    ctx, cancel := context.WithCancel(context.Background())
    defer cancel()
    collector := &Collector{}
    collector.telemetryMu.Lock()
    callbackStarted := make(chan struct{})
    var once sync.Once
    collector.telemetryWorker = lifecycle.Start(ctx, "route_event_stop_test_845", func(workerCtx context.Context) {
        once.Do(func() { close(callbackStarted) })
        collector.RefreshRouteTelemetry("model_reload")
        <-workerCtx.Done()
    })
    <-callbackStarted
    done := make(chan struct{})
    go func() {
        collector.stopRouteTelemetry()
        close(done)
    }()
    time.Sleep(20 * time.Millisecond)
    collector.telemetryMu.Unlock()
    select {
    case <-done:
    case <-time.After(time.Second):
        t.Fatal("Stop deadlocked while joining an event callback")
    }
}

func Test845RouteTelemetryRejectsRemotePublisherAndClockJumps(t *testing.T) {
    cfg := &config.HardwareConfig{}
    cfg.MLXMetrics.URL = "http://192.0.2.1:11434/metrics"
    collector := NewCollector(cfg)
    if err := collector.ConfigureRouteTelemetry(config.RouteTelemetryConfig{SHMEnabled: true, StaleMS: 250}, "", ""); err == nil {
        t.Fatal("remote publisher cannot share host mmap or UDS")
    }
    if age := snapshotAge(&RouteSnapshot{MonotonicNS: monotonicRouteClockNS() + uint64(time.Second)}); age >= 0 {
        t.Fatalf("future publisher timestamp must be stale, got %s", age)
    }
    if age := snapshotAge(&RouteSnapshot{}); age >= 0 {
        t.Fatalf("missing publisher timestamp must be stale, got %s", age)
    }
}

func Test845RouteTelemetryDerivesLocalPublisherPaths(t *testing.T) {
    snapshotPath, socketPath, err := RouteTelemetryPaths("http://127.0.0.1:11434/metrics")
    if err != nil {
        t.Fatal(err)
    }
    if snapshotPath != "/tmp/fusion-mlx-route-snapshot-11434.bin" || socketPath != "/tmp/fusion-mlx-route-events-11434.sock" {
        t.Fatalf("unexpected publisher paths: %q %q", snapshotPath, socketPath)
    }
    if len(socketPath) >= 104 {
        t.Fatalf("derived UDS path must include space for its NUL terminator: %d", len(socketPath))
    }
}

func Test845RouteTelemetryRejectsUnusableDerivedUDSPath(t *testing.T) {
    snapshotPath, socketPath, err := RouteTelemetryPaths("http://[::1]:65535/metrics")
    if err != nil {
        t.Fatal(err)
    }
    if snapshotPath != "/tmp/fusion-mlx-route-snapshot-65535.bin" ||
        socketPath != "/tmp/fusion-mlx-route-events-65535.sock" {
        t.Fatalf("unexpected publisher paths: %q %q", snapshotPath, socketPath)
    }
    if len(socketPath) >= 104 {
        t.Fatalf("derived UDS path exceeds the portable macOS limit: %d", len(socketPath))
    }
}

func Test845ConfigureRouteTelemetryRejectsLongExplicitUDSPath(t *testing.T) {
    collector := NewCollector(&config.HardwareConfig{})
    snapshotPath := filepath.Join(t.TempDir(), "route.bin")
    socketPath := "/tmp/" + strings.Repeat("s", 98)
    if len(socketPath) != 103 {
        t.Fatalf("unexpected boundary fixture length: %d", len(socketPath))
    }
    if err := collector.ConfigureRouteTelemetry(config.RouteTelemetryConfig{SHMEnabled: true, StaleMS: 250}, snapshotPath, socketPath); err != nil {
        t.Fatalf("103-byte UDS path must retain space for its NUL terminator: %v", err)
    }
    collector = NewCollector(&config.HardwareConfig{})
    socketPath = "/tmp/" + strings.Repeat("s", 99)
    err := collector.ConfigureRouteTelemetry(config.RouteTelemetryConfig{SHMEnabled: true, StaleMS: 250}, snapshotPath, socketPath)
    if err == nil || !strings.Contains(err.Error(), "104") {
        t.Fatalf("oversized UDS path must be rejected before listener startup: %v", err)
    }
    collector.telemetryMu.Lock()
    started := collector.telemetryStarted
    configuredPath := collector.routeSocketPath
    collector.telemetryMu.Unlock()
    if started || configuredPath != "" {
        t.Fatalf("invalid socket path must not leave partial configuration: started=%v path=%q", started, configuredPath)
    }
}
