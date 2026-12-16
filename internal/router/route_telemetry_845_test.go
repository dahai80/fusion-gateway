package router

import (
    "context"
    "encoding/binary"
    "fmt"
    "net/http"
    "net/http/httptest"
    "os"
    "path/filepath"
    "strings"
    "sync/atomic"
    "testing"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/hardware"
    "github.com/fusion-gateway/fusion-gateway/internal/tokenizer"
    "golang.org/x/sys/unix"
)

func route845MissingSocketPath() string {
    return fmt.Sprintf("/tmp/fg845-%d.sock", os.Getpid())
}

func route845MonotonicNS(t *testing.T) uint64 {
    t.Helper()
    var ts unix.Timespec
    if err := unix.ClockGettime(unix.CLOCK_UPTIME_RAW, &ts); err != nil {
        t.Fatal(err)
    }
    return uint64(ts.Sec)*uint64(time.Second) + uint64(ts.Nsec)
}

func Test845DecisionRevalidatesRealSnapshotBeforeRouting(t *testing.T) {
    path := write845RouterSnapshot(t)
    for _, stale := range []bool{false, true} {
        t.Run(map[bool]string{false: "fresh", true: "stale"}[stale], func(t *testing.T) {
            collector := new845RouterTelemetryCollector(t, path)
            now := route845MonotonicNS(t)
            if stale {
                now -= uint64(time.Second)
            }
            file, err := os.OpenFile(path, os.O_RDWR, 0)
            if err != nil {
                t.Fatal(err)
            }
            mapped, err := unix.Mmap(int(file.Fd()), 0, 128, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
            file.Close()
            if err != nil {
                t.Fatal(err)
            }
            binary.LittleEndian.PutUint64(mapped[16:24], now)
            unix.Munmap(mapped)
            collector.RefreshRouteTelemetry("initial_poll")
            cfg := &config.ConfigSnapshot{Config: config.DefaultConfig()}
            cfg.Config.Backends = map[string]config.BackendConfig{
                "test-cloud": {Type: "openai-compatible", Enabled: true, BaseURL: "https://cloud.invalid"},
            }
            cfg.Config.Routing.Mode = "hybrid"
            cfg.Config.Routing.Signals.Enabled = true
            cfg.Config.Routing.Fallback.Enabled = true
            cfg.Config.Routing.Fallback.ModelMapping = map[string]string{"test-model": "cloud-model"}
            engine := NewEngine(cfg, collector)
            engine.SetLocalReady(true)
            engine.SetLocalModels(func() map[string]bool { return map[string]bool{"test-model": true} })
            ctx := tokenizer.WithTokenBudget(config.WithSnapshot(context.Background(), cfg), tokenizer.TokenBudget{InputTokens: 1, TotalBudget: 2})
            decision := engine.Decide(ctx, &RouteRequest{Model: "test-model"})
            if stale && decision.Backend == LocalBackend {
                t.Fatalf("stale pressure must not remain in the routing decision: %+v", decision)
            }
            if !stale && decision.Reason != "local_mem_pressure_offload" {
                t.Fatalf("fresh critical pressure not applied at decision time: %+v", decision)
            }
            expected := hardware.TelemetrySourceSHM
            if stale {
                expected = hardware.TelemetrySourceStaleFallback
            }
            if got := collector.Latest().TelemetrySource; got != expected {
                t.Fatalf("decision telemetry source = %q, want %q", got, expected)
            }
        })
    }
}

func Test845DecisionDoesNotBlockOnHTTPFallback(t *testing.T) {
    var calls atomic.Int64
    release := make(chan struct{})
    metrics := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        if calls.Add(1) > 1 {
            <-release
        }
        _, _ = w.Write([]byte("fusion_mlx_memory_pressure_level{level=\"critical\"} 1\n"))
    }))
    defer metrics.Close()
    cfg := &config.HardwareConfig{}
    cfg.Enabled = true
    cfg.MLXMetrics.Enabled = true
    cfg.MLXMetrics.URL = metrics.URL + "/metrics"
    collector := hardware.NewCollector(cfg)
    if err := collector.ConfigureRouteTelemetry(config.RouteTelemetryConfig{SHMEnabled: true, StaleMS: 250}, filepath.Join(t.TempDir(), "absent.bin"), route845MissingSocketPath()); err != nil {
        t.Fatal(err)
    }
    defer collector.Stop()
    collector.RefreshRouteTelemetry("initial_poll")
    snapshot := &config.ConfigSnapshot{Config: config.DefaultConfig()}
    snapshot.Config.Routing.Signals.Enabled = true
    snapshot.Config.Routing.Fallback.Enabled = true
    snapshot.Config.Routing.Fallback.ModelMapping = map[string]string{"test-model": "cloud-model"}
    snapshot.Config.Backends = map[string]config.BackendConfig{
        "test-cloud": {Type: "openai-compatible", Enabled: true, BaseURL: "https://cloud.invalid"},
    }
    engine := NewEngine(snapshot, collector)
    engine.SetLocalReady(true)
    engine.SetLocalModels(func() map[string]bool { return map[string]bool{"test-model": true} })
    ctx := tokenizer.WithTokenBudget(config.WithSnapshot(context.Background(), snapshot), tokenizer.TokenBudget{InputTokens: 1, TotalBudget: 2})
    done := make(chan *RouteDecision, 1)
    go func() { done <- engine.Decide(ctx, &RouteRequest{Model: "test-model"}) }()
    select {
    case decision := <-done:
        close(release)
        if decision.Backend == LocalBackend || decision.Reason != "local_mem_pressure_offload" {
            t.Fatalf("cached HTTP evidence not used by decision: %+v", decision)
        }
    case <-time.After(250 * time.Millisecond):
        close(release)
        <-done
        t.Fatal("decision blocked on synchronous HTTP fallback")
    }
}

func Test845DecisionDoesNotPublishMissingSnapshotAsHTTPMetrics(t *testing.T) {
    collector := new845RouterTelemetryCollector(t, filepath.Join(t.TempDir(), "absent.bin"))
    collector.RefreshRouteTelemetry("initial_poll")
    cfg := &config.ConfigSnapshot{Config: config.DefaultConfig()}
    cfg.Config.Routing.Signals.Enabled = true
    cfg.Config.Routing.Fallback.Enabled = true
    cfg.Config.Routing.Fallback.ModelMapping = map[string]string{"test-model": "cloud-model"}
    cfg.Config.Backends = map[string]config.BackendConfig{
        "test-cloud": {Type: "openai-compatible", Enabled: true, BaseURL: "https://cloud.invalid"},
    }
    engine := NewEngine(cfg, collector)
    engine.SetLocalReady(true)
    engine.SetLocalModels(func() map[string]bool { return map[string]bool{"test-model": true} })
    ctx := tokenizer.WithTokenBudget(config.WithSnapshot(context.Background(), cfg), tokenizer.TokenBudget{InputTokens: 1, TotalBudget: 2})
    if decision := engine.Decide(ctx, &RouteRequest{Model: "test-model"}); decision.Backend == LocalBackend {
        t.Fatalf("missing snapshot must use real HTTP pressure evidence: %+v", decision)
    }
}

func write845RouterSnapshot(t *testing.T) string {
    t.Helper()
    buf := make([]byte, 128)
    binary.LittleEndian.PutUint32(buf[0:4], 0x464D5253)
    binary.LittleEndian.PutUint32(buf[4:8], 1)
    binary.LittleEndian.PutUint64(buf[8:16], 2)
    binary.LittleEndian.PutUint32(buf[24:28], 2)
    binary.LittleEndian.PutUint32(buf[64:68], 32)
    path := filepath.Join(t.TempDir(), "route.bin")
    file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o600)
    if err != nil {
        t.Fatal(err)
    }
    if err := file.Truncate(128); err != nil {
        file.Close()
        t.Fatal(err)
    }
    mapped, err := unix.Mmap(int(file.Fd()), 0, 128, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
    file.Close()
    if err != nil {
        t.Fatal(err)
    }
    binary.LittleEndian.PutUint64(buf[16:24], route845MonotonicNS(t))
    copy(mapped, buf)
    unix.Munmap(mapped)
    return path
}

func new845RouterTelemetryCollector(t *testing.T, path string) *hardware.Collector {
    t.Helper()
    metrics := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        _, _ = w.Write([]byte("fusion_mlx_memory_pressure_level{level=\"critical\"} 1\n"))
    }))
    t.Cleanup(metrics.Close)
    cfg := &config.HardwareConfig{}
    cfg.Enabled = true
    cfg.MLXMetrics.Enabled = true
    cfg.MLXMetrics.URL = metrics.URL + "/metrics"
    collector := hardware.NewCollector(cfg)
    if err := collector.ConfigureRouteTelemetry(config.RouteTelemetryConfig{SHMEnabled: true, StaleMS: 250}, path, route845MissingSocketPath()); err != nil {
        t.Fatal(err)
    }
    t.Cleanup(collector.Stop)
    return collector
}

func Test845RoutingDecisionLogsTelemetrySource(t *testing.T) {
    for _, source := range []string{"", hardware.TelemetrySourceHTTP, hardware.TelemetrySourceSHM, hardware.TelemetrySourceStaleFallback} {
        t.Run(source, func(t *testing.T) {
            logs := capture577Logs(t)
            cfg := &config.ConfigSnapshot{Config: config.DefaultConfig()}
            cfg.Config.Routing.Mode = "local"
            collector := hardware.NewCollector(&cfg.Config.Hardware)
            collector.SetLatestForTest(hardware.HardwareMetrics{TelemetrySource: source})
            engine := NewEngine(cfg, collector)
            ctx := tokenizer.WithTokenBudget(config.WithSnapshot(context.Background(), cfg), tokenizer.TokenBudget{InputTokens: 1, TotalBudget: 2})
            decision := engine.Decide(ctx, &RouteRequest{Model: "test-model"})
            if decision == nil {
                t.Fatal("missing local decision")
            }
            output := logs.String()
            expected := source
            if expected == "" {
                expected = hardware.TelemetrySourceHTTP
            }
            if !strings.Contains(output, "routing_reason=") || !strings.Contains(output, "telemetry_source="+expected) {
                t.Fatalf("decision log lacks actual telemetry source: %s", output)
            }
        })
    }
}
