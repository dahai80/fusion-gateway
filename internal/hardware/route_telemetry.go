package hardware

import (
    "context"
    "errors"
    "fmt"
    "log/slog"
    "net"
    "net/url"
    "path/filepath"
    "strconv"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/lifecycle"
    "github.com/fusion-gateway/fusion-gateway/internal/logthrottle"
)

const (
    defaultRouteTelemetryStaleMS = 250
    routeTelemetryMaxUDSPathBytes = 104
)

var routeTelemetryWarn = logthrottle.New(time.Minute)

func RouteTelemetryPaths(metricsURL string) (string, string, error) {
    parsed, err := url.Parse(metricsURL)
    if err != nil {
        return "", "", fmt.Errorf("parse mlx metrics URL: %w", err)
    }
    hostname := parsed.Hostname()
    if ip := net.ParseIP(hostname); ip == nil || !ip.IsLoopback() {
        return "", "", fmt.Errorf("route telemetry requires a loopback mlx metrics host, got %q", hostname)
    }
    port := parsed.Port()
    if port == "" {
        port = "80"
        if parsed.Scheme == "https" {
            port = "443"
        }
    }
    number, err := strconv.Atoi(port)
    if err != nil || number < 1 || number > 65535 {
        return "", "", fmt.Errorf("invalid mlx metrics port %q", port)
    }
    snapshotPath := filepath.Join("/tmp", "fusion-mlx-route-snapshot-"+port+".bin")
    socketPath := filepath.Join("/tmp", "fusion-mlx-route-events-"+port+".sock")
    if err := validateRouteTelemetryUDSPath(socketPath); err != nil {
        return "", "", err
    }
    return snapshotPath, socketPath, nil
}

func validateRouteTelemetryUDSPath(path string) error {
    if len(path) >= routeTelemetryMaxUDSPathBytes {
        return fmt.Errorf("route telemetry UDS path is %d bytes; must be shorter than %d bytes including its NUL terminator", len(path), routeTelemetryMaxUDSPathBytes)
    }
    return nil
}

func (c *Collector) ConfigureRouteTelemetry(cfg config.RouteTelemetryConfig, snapshotPath, socketPath string) error {
    c.telemetryMu.Lock()
    defer c.telemetryMu.Unlock()
    if c.telemetryStarted {
        return errors.New("route telemetry must be configured before collector start")
    }
    if !cfg.SHMEnabled {
        return nil
    }
    if cfg.StaleMS == 0 {
        cfg.StaleMS = defaultRouteTelemetryStaleMS
    }
    if cfg.StaleMS < 0 {
        return fmt.Errorf("route telemetry stale window must be positive")
    }
    if snapshotPath == "" {
        var err error
        curURL, _ := currentMLXMetricsTarget()
        snapshotPath, _, err = RouteTelemetryPaths(curURL)
        if err != nil {
            return err
        }
    }
    if socketPath == "" {
        curURL, _ := currentMLXMetricsTarget()
        _, derivedSocketPath, err := RouteTelemetryPaths(curURL)
        if err != nil {
            return err
        }
        socketPath = derivedSocketPath
    }
    if err := validateRouteTelemetryUDSPath(socketPath); err != nil {
        return err
    }
    c.telemetry = cfg
    c.telemetryStale = time.Duration(cfg.StaleMS) * time.Millisecond
    c.routeSnapshotPath = snapshotPath
    c.routeSocketPath = socketPath
    return nil
}

func (c *Collector) SetRouteTransitionHandler(handler func(context.Context, string)) {
    c.telemetryMu.Lock()
    defer c.telemetryMu.Unlock()
    c.telemetryTransition = handler
}

func (c *Collector) startRouteTelemetry(ctx context.Context) {
    c.telemetryMu.Lock()
    if !c.telemetry.SHMEnabled {
        c.telemetryMu.Unlock()
        return
    }
    listener := newRouteEventListener(c.routeSocketPath, func(event string) {
        c.RefreshRouteTelemetry(event)
        c.telemetryMu.Lock()
        handler := c.telemetryTransition
        c.telemetryMu.Unlock()
        if handler != nil {
            handler(ctx, event)
        }
    })
    c.telemetryWorker = lifecycle.Start(ctx, "mlx_route_event_listener", listener.run)
    c.telemetryStarted = true
    c.telemetryMu.Unlock()
    slog.Info("mlx route shared-memory telemetry enabled",
        "snapshot", c.routeSnapshotPath, "socket", c.routeSocketPath,
        "stale_ms", c.telemetry.StaleMS)
}

func (c *Collector) stopRouteTelemetry() {
    c.telemetryMu.Lock()
    worker := c.telemetryWorker
    c.telemetryWorker = nil
    c.telemetryStarted = false
    c.telemetryMu.Unlock()
    if worker != nil {
        worker.Stop()
    }
    c.telemetryMu.Lock()
    defer c.telemetryMu.Unlock()
    if c.routeReader != nil {
        if err := c.routeReader.Close(); err != nil {
            slog.Warn("mlx route snapshot close failed", "error", err)
        }
        c.routeReader = nil
    }
}

func (c *Collector) RouteMetricsForDecision() HardwareMetrics {
    c.telemetryMu.Lock()
    defer c.telemetryMu.Unlock()
    metrics := c.Latest()
    if !c.telemetry.SHMEnabled {
        return metrics
    }
    snapshot, source, err := c.readFreshRouteSnapshot()
    if err != nil {
        if allowed, suppressed := routeTelemetryWarn.AllowWithSuppressed(source); allowed {
            slog.Warn("mlx route snapshot unavailable at decision time, retaining cached HTTP telemetry",
                "error", err, "suppressed", suppressed)
        }
        if metrics.TelemetrySource == TelemetrySourceSHM {
            clearRouteSnapshotFields(&metrics)
        }
        metrics.TelemetrySource = source
        return metrics
    }
    clearRouteSnapshotFields(&metrics)
    snapshot.ApplyTo(&metrics)
    return metrics
}

func (c *Collector) RefreshRouteTelemetry(event string) {
    c.telemetryMu.Lock()
    defer c.telemetryMu.Unlock()
    if !c.telemetry.SHMEnabled {
        return
    }
    c.refreshRouteTelemetryLocked(event, HardwareMetrics{}, false, nil)
}

func (c *Collector) refreshRouteTelemetryLocked(event string, host HardwareMetrics, hasHostSample bool, hostErr error) {
    snapshot, source, readErr := c.readFreshRouteSnapshot()
    if readErr != nil {
        if allowed, suppressed := routeTelemetryWarn.AllowWithSuppressed(source); allowed {
            slog.Warn("mlx route snapshot unavailable, using HTTP telemetry",
                "event", event, "error", readErr, "suppressed", suppressed)
        }
    }
    c.mu.RLock()
    base := c.latest
    c.mu.RUnlock()
    if !hasHostSample {
        preserveHostMetrics(&base, &host)
        host.CollectionError = base.CollectionError
        host.CollectTime = base.CollectTime
    } else {
        host.CollectionError = hostErr
    }
    if readErr == nil {
        preserveHTTPOnlyMetrics(&base, &host)
        clearRouteSnapshotFields(&host)
        snapshot.ApplyTo(&host)
        c.storeLatest(host)
        slog.Debug("mlx route telemetry refreshed",
            "event", event, "source", source, "sequence", snapshot.Seq,
            "snapshot_age", snapshotAge(snapshot))
        return
    }
    host.TelemetrySource = source
    clearRouteSnapshotFields(&host)
    clearHTTPOnlyMetrics(&host)
    if c.cfg != nil && c.cfg.MLXMetrics.Enabled {
        if err := collectMLXMetricsFn(&host); err != nil {
            slog.Warn("mlx route HTTP fallback failed", "event", event, "error", err)
        }
    }
    c.storeLatest(host)
    slog.Debug("mlx route telemetry refreshed",
        "event", event, "source", source)
}

func preserveHostMetrics(previous, next *HardwareMetrics) {
    next.TotalMemory = previous.TotalMemory
    next.UsedMemory = previous.UsedMemory
    next.MemoryUsedRatio = previous.MemoryUsedRatio
    next.SwapTotal = previous.SwapTotal
    next.SwapUsed = previous.SwapUsed
    next.SwapPageInRate = previous.SwapPageInRate
    next.SwapPageOutRate = previous.SwapPageOutRate
    next.GPUDeviceUtilization = previous.GPUDeviceUtilization
    next.GPURendererUtilization = previous.GPURendererUtilization
    next.GPUTilerUtilization = previous.GPUTilerUtilization
    next.GPUAllocMemory = previous.GPUAllocMemory
    next.GPUInUseMemory = previous.GPUInUseMemory
    next.GPUCoreCount = previous.GPUCoreCount
}

func preserveHTTPOnlyMetrics(previous, next *HardwareMetrics) {
    next.MLXActiveMemory = previous.MLXActiveMemory
    next.MLXModelsLoaded = previous.MLXModelsLoaded
    next.MLXRequestsTotal = previous.MLXRequestsTotal
    next.MLXTTFTP95Seconds = previous.MLXTTFTP95Seconds
    next.MLXTrainingActive = previous.MLXTrainingActive
    next.MLXMetalPeakBytes = previous.MLXMetalPeakBytes
    next.MLXMetalWiredBytes = previous.MLXMetalWiredBytes
    next.SpecMetrics = previous.SpecMetrics
}

func clearHTTPOnlyMetrics(m *HardwareMetrics) {
    m.MLXActiveMemory = 0
    m.MLXModelsLoaded = 0
    m.MLXRequestsTotal = 0
    m.MLXTTFTP95Seconds = 0
    m.MLXTrainingActive = false
    m.MLXMetalPeakBytes = 0
    m.MLXMetalWiredBytes = 0
    m.SpecMetrics = nil
}

func (c *Collector) readFreshRouteSnapshot() (*RouteSnapshot, string, error) {
    if c.routeReader == nil {
        reader, err := OpenRouteShmReader(c.routeSnapshotPath)
        if err != nil {
            return nil, TelemetrySourceHTTP, err
        }
        c.routeReader = reader
    }
    snapshot, err := c.routeReader.ReadSnapshot()
    if err == nil {
        age := snapshotAge(snapshot)
        if age < 0 || age > c.telemetryStale {
            err = fmt.Errorf("snapshot age %s exceeds stale window %s", age, c.telemetryStale)
        }
    }
    if err == nil {
        return snapshot, TelemetrySourceSHM, nil
    }
    source := TelemetrySourceHTTP
    if snapshot != nil {
        source = TelemetrySourceStaleFallback
    }
    if closeErr := c.routeReader.Close(); closeErr != nil {
        slog.Warn("mlx route snapshot reset failed", "error", closeErr)
    }
    c.routeReader = nil
    return nil, source, err
}

func clearRouteSnapshotFields(m *HardwareMetrics) {
    m.MLXMemoryPressureLevel = 0
    m.MLXHeadroomBytes = 0
    m.MLXPrefixHitRate = 0
    m.MLXKVHotBlocksFree = 0
    m.MLXKVColdTierBytes = 0
    m.MLXRunningBatch = 0
    m.MLXMaxBatch = 0
    m.MLXRequestsWaiting = 0
    m.MLXInferenceQueueDepth = 0
    m.MLXQueuedPromptTokens = 0
    m.MLXHeadOfLineWaitMS = 0
    m.MLXHeadOfLineWaitP50MS = 0
    m.MLXHeadOfLineWaitP95MS = 0
}
