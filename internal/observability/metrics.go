package observability

import (
    "net/http"
    "sync/atomic"

    "github.com/prometheus/client_golang/prometheus"
    "github.com/prometheus/client_golang/prometheus/promhttp"
)

var (
    registry *prometheus.Registry

    requestsTotal *prometheus.CounterVec
    requestDuration *prometheus.HistogramVec
    tokensTotal *prometheus.CounterVec
    genAITokensTotal *prometheus.CounterVec
    routeDecisions *prometheus.CounterVec
    canaryRouted *prometheus.CounterVec
    circuitBreakerState *prometheus.GaugeVec
    circuitBreakerTrips *prometheus.CounterVec
    hwMemoryUsedRatio prometheus.Gauge
    hwSwapUsedBytes prometheus.Gauge
    hwSwapPageInRate prometheus.Gauge
    hwSwapPageOutRate prometheus.Gauge
    hwGPUDeviceUtilization prometheus.Gauge
    hwGPURendererUtilization prometheus.Gauge
    hwGPUTilerUtilization prometheus.Gauge
    hwGPUMemoryInUseBytes prometheus.Gauge
    hwGPUMemoryAllocBytes prometheus.Gauge
    hwMLXActiveMemoryBytes prometheus.Gauge
    hwMLXModelsLoaded prometheus.Gauge
    hwMLXInferenceQueueDepth prometheus.Gauge
    hwCollectionErrors *prometheus.CounterVec
    configVersion prometheus.Gauge
    inFlightRequests *prometheus.GaugeVec

    // #204: classifier latency SLO. The <15ms SLO is asserted in mock tests
    // but was only logged at runtime — no metric to alert on. Expose a
    // histogram (full distribution) + a breach counter (alert trigger).
    classifierLatency *prometheus.HistogramVec
    classifierSLOBreaches *prometheus.CounterVec

    // #281: shell heartbeat denials. The WARN log line is throttled per
    // (id, reason); this counter records EVERY denial so a permanently
    // misconfigured module stays observable in /metrics.
    shellHeartbeatDenied *prometheus.CounterVec

    // #535: dispatch-time half-open probe admission denials.
    halfOpenProbeDenied *prometheus.CounterVec

    // #282: invalid-key rejections by hash prefix. A client stuck on a
    // rotated/stale key shows up as a recurring label value — spot it in
    // /metrics without log grepping.
    authInvalidKey *prometheus.CounterVec

    // #283: OTel internal errors (mostly failed export batches when no
    // collector listens). The log line is throttled; this counter is not.
    otelErrors prometheus.Counter

    // Plan §5.2: TTFT/TPOT latency histograms (see init for bucket rationale).
    requestTTFT *prometheus.HistogramVec
    requestTPOT *prometheus.HistogramVec

    // Plan §4.2: persistence sink health. Written counters so a full/dropped
    // queue is visible in /metrics without log scraping; enqueue drops during
    // a PG outage are the "degraded but serving" signal.
    persistEnqueued prometheus.Counter
    persistWritten  prometheus.Counter
    persistDropped  prometheus.Counter

    // #847: fair-dispatch observability (bounded labels: reason class, mode).
    fairDispatchRejections *prometheus.CounterVec
    fairShadowDivergence   prometheus.Counter
    fairQueueWaiters       *prometheus.GaugeVec
    fairQueueOccupied      *prometheus.GaugeVec

    localRequests  atomic.Int64
    cloudRequests  atomic.Int64
    totalRequests  atomic.Int64
    localSuccesses  atomic.Int64
    localFailures   atomic.Int64
    cloudSuccesses  atomic.Int64
    cloudFailures  atomic.Int64

    cloudInFlight  atomic.Int64
)

func init() {
    registry = prometheus.NewRegistry()

    requestsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
        Name: "fusion_gateway_requests_total",
        Help: "Total requests processed",
    }, []string{"backend", "model", "status"})

    requestDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
        Name:    "fusion_gateway_request_duration_seconds",
        Help:    "Request duration in seconds",
        Buckets: prometheus.DefBuckets,
    }, []string{"backend", "model"})

    tokensTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
        Name: "fusion_gateway_request_tokens_total",
        Help: "Total tokens processed",
    }, []string{"direction", "backend"})

    // #898: OpenTelemetry GenAI semantic-convention view of token usage so
    // fusion-mlx <-> fusion-gateway <-> fusion-supervisor metrics join by
    // convention. Same data as request_tokens_total, standard attribute
    // names (gen_ai.system / gen_ai.request.model / gen_ai.token.type).
    genAITokensTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
        Name: "fusion_gateway_gen_ai_tokens_total",
        Help: "Total tokens processed, OpenTelemetry GenAI semantic-convention attributes",
    }, []string{"gen_ai_system", "gen_ai_request_model", "gen_ai_token_type"})

    routeDecisions = prometheus.NewCounterVec(prometheus.CounterOpts{
        Name: "fusion_gateway_route_decisions_total",
        Help: "Route decision counts",
    }, []string{"backend", "reason"})

    // #836: canary sampling outcome per base model — variant=stable counts
    // requests that sampled OUT of the canary so the share is reconstructible
    // from /metrics alone.
    canaryRouted = prometheus.NewCounterVec(prometheus.CounterOpts{
        Name: "fusion_gateway_canary_routed_total",
        Help: "Canary routing outcomes for local backend requests",
    }, []string{"model", "variant"})

    circuitBreakerState = prometheus.NewGaugeVec(prometheus.GaugeOpts{
        Name: "fusion_gateway_circuit_breaker_state",
        Help: "Circuit breaker state (0=closed, 1=open, 2=half_open)",
    }, []string{"backend"})

    circuitBreakerTrips = prometheus.NewCounterVec(prometheus.CounterOpts{
        Name: "fusion_gateway_circuit_breaker_trips_total",
        Help: "Circuit breaker trip counts",
    }, []string{"backend", "reason"})

    hwMemoryUsedRatio = prometheus.NewGauge(prometheus.GaugeOpts{
        Name: "fusion_gateway_hw_memory_used_ratio",
        Help: "System memory usage ratio",
    })

    hwSwapUsedBytes = prometheus.NewGauge(prometheus.GaugeOpts{
        Name: "fusion_gateway_hw_swap_used_bytes",
        Help: "Swap used bytes",
    })

    hwSwapPageInRate = prometheus.NewGauge(prometheus.GaugeOpts{
        Name: "fusion_gateway_hw_swap_page_in_rate",
        Help: "Swap page-in rate (pages/s)",
    })

    hwSwapPageOutRate = prometheus.NewGauge(prometheus.GaugeOpts{
        Name: "fusion_gateway_hw_swap_page_out_rate",
        Help: "Swap page-out rate (pages/s)",
    })

    hwGPUDeviceUtilization = prometheus.NewGauge(prometheus.GaugeOpts{
        Name: "fusion_gateway_hw_gpu_device_utilization",
        Help: "GPU Device utilization ratio (IOKit AGXAccelerator)",
    })

    hwGPURendererUtilization = prometheus.NewGauge(prometheus.GaugeOpts{
        Name: "fusion_gateway_hw_gpu_renderer_utilization",
        Help: "GPU Renderer utilization ratio (IOKit AGXAccelerator)",
    })

    hwGPUTilerUtilization = prometheus.NewGauge(prometheus.GaugeOpts{
        Name: "fusion_gateway_hw_gpu_tiler_utilization",
        Help: "GPU Tiler utilization ratio (IOKit AGXAccelerator)",
    })

    hwGPUMemoryInUseBytes = prometheus.NewGauge(prometheus.GaugeOpts{
        Name: "fusion_gateway_hw_gpu_memory_in_use_bytes",
        Help: "GPU in-use memory bytes (IOKit AGXAccelerator)",
    })

    hwGPUMemoryAllocBytes = prometheus.NewGauge(prometheus.GaugeOpts{
        Name: "fusion_gateway_hw_gpu_memory_alloc_bytes",
        Help: "GPU allocated memory bytes (IOKit AGXAccelerator)",
    })

    hwMLXActiveMemoryBytes = prometheus.NewGauge(prometheus.GaugeOpts{
        Name: "fusion_gateway_hw_mlx_active_memory_bytes",
        Help: "MLX active memory bytes (fusion-mlx /metrics)",
    })

    hwMLXModelsLoaded = prometheus.NewGauge(prometheus.GaugeOpts{
        Name: "fusion_gateway_hw_mlx_models_loaded",
        Help: "MLX models loaded count (fusion-mlx /metrics)",
    })

    hwMLXInferenceQueueDepth = prometheus.NewGauge(prometheus.GaugeOpts{
        Name: "fusion_gateway_hw_mlx_inference_queue_depth",
        Help: "MLX inference queue depth (fusion-mlx /metrics)",
    })

    hwCollectionErrors = prometheus.NewCounterVec(prometheus.CounterOpts{
        Name: "fusion_gateway_hw_collection_errors_total",
        Help: "Hardware metrics collection errors",
    }, []string{"source"})

    configVersion = prometheus.NewGauge(prometheus.GaugeOpts{
        Name: "fusion_gateway_config_version",
        Help: "Current config version number",
    })

    inFlightRequests = prometheus.NewGaugeVec(prometheus.GaugeOpts{
        Name: "fusion_gateway_in_flight_requests",
        Help: "In-flight request count",
    }, []string{"backend"})

    // Plan §5.2 (archi doc fusion-gateway-seriazation-1015.md): TTFT/TPOT
    // histograms mirror the RequestLog columns into Prometheus so /metrics
    // gives an immediate latency read while the PG-backed reports carry the
    // long-term trend. ttft covers 50ms..4min; tpot covers 5ms..2.5s per
    // output token.
    requestTTFT = prometheus.NewHistogramVec(prometheus.HistogramOpts{
        Name:    "fusion_gateway_request_ttft_seconds",
        Help:    "Time to first token (stream: first content chunk; non-stream: full response), from request start",
        Buckets: []float64{0.05, 0.1, 0.25, 0.5, 1, 2, 4, 8, 16, 30, 60, 120, 240},
    }, []string{"backend", "model"})
    requestTPOT = prometheus.NewHistogramVec(prometheus.HistogramOpts{
        Name:    "fusion_gateway_request_tpot_seconds",
        Help:    "Mean time per output token (stream inter-chunk gap mean); absent for non-stream",
        Buckets: []float64{0.005, 0.01, 0.02, 0.04, 0.08, 0.16, 0.32, 0.64, 1.28, 2.56},
    }, []string{"backend", "model"})

    // #204: classifier latency SLO metrics.
    classifierLatency = prometheus.NewHistogramVec(prometheus.HistogramOpts{
        Name:    "fusion_gateway_classifier_latency_seconds",
        Help:    "Intent classifier round-trip latency (classifyAndLog)",
        Buckets: []float64{0.005, 0.01, 0.015, 0.025, 0.05, 0.1, 0.25, 0.5},
    }, []string{"source"})
    classifierSLOBreaches = prometheus.NewCounterVec(prometheus.CounterOpts{
        Name: "fusion_gateway_classifier_slo_breach_total",
        Help: "Intent classifier SLO breaches (latency > 15ms threshold)",
    }, []string{"source"})

    shellHeartbeatDenied = prometheus.NewCounterVec(prometheus.CounterOpts{
        Name: "fusion_gateway_shell_heartbeat_denied_total",
        Help: "Shell heartbeat denials (log line throttled; counter is not)",
    }, []string{"module_id", "reason"})

    // #535: local decisions denied the half-open probe at the dispatch-time
    // admission gate (single-probe rule) and diverted to cloud — visible
    // probe pressure, no longer silent.
    halfOpenProbeDenied = prometheus.NewCounterVec(prometheus.CounterOpts{
        Name: "fusion_gateway_half_open_probe_denied_total",
        Help: "Local decisions diverted because the half-open probe slot was busy",
    }, []string{"backend", "breaker_state"})

    authInvalidKey = prometheus.NewCounterVec(prometheus.CounterOpts{
        Name: "fusion_gateway_auth_invalid_key_total",
        Help: "Invalid API key rejections by key hash prefix (8 hex chars, non-secret)",
    }, []string{"hash_prefix"})

    otelErrors = prometheus.NewCounter(prometheus.CounterOpts{
        Name: "fusion_gateway_otel_errors_total",
        Help: "OTel internal errors (export failures etc.; log throttled, counter not)",
    })

    persistEnqueued = prometheus.NewCounter(prometheus.CounterOpts{
        Name: "fusion_gateway_persist_enqueued_total",
        Help: "Request-log entries enqueued to the PostgreSQL persistence sink (plan §4.2)",
    })
    persistWritten = prometheus.NewCounter(prometheus.CounterOpts{
        Name: "fusion_gateway_persist_written_total",
        Help: "Request-log entries successfully written to PostgreSQL",
    })
    persistDropped = prometheus.NewCounter(prometheus.CounterOpts{
        Name: "fusion_gateway_persist_dropped_total",
        Help: "Persistence entries dropped (queue full keep-new eviction, or shutdown)",
    })

    // #847: fair-dispatch observability. Reason labels are a closed set
    // (queue_full, tenant_queue_full, timeout, accounting_unavailable) and
    // mode is shadow|enforced — both bounded per the label-cardinality rule.
    fairDispatchRejections = prometheus.NewCounterVec(prometheus.CounterOpts{
        Name: "fusion_gateway_fair_dispatch_rejections_total",
        Help: "Fair local dispatch rejections by reason (issue #847)",
    }, []string{"reason"})
    fairShadowDivergence = prometheus.NewCounter(prometheus.CounterOpts{
        Name: "fusion_gateway_fair_shadow_divergence_total",
        Help: "Shadow-mode dispatches where the fair pick differed from FCFS head",
    })
    fairQueueWaiters = prometheus.NewGaugeVec(prometheus.GaugeOpts{
        Name: "fusion_gateway_fair_queue_waiters",
        Help: "Fair queue waiter count by mode",
    }, []string{"mode"})
    fairQueueOccupied = prometheus.NewGaugeVec(prometheus.GaugeOpts{
        Name: "fusion_gateway_fair_queue_occupied",
        Help: "Fair queue occupied capacity by mode",
    }, []string{"mode"})

    // EI6: tokenizer_calibration_deviation removed — it was declared but never
    // had a write path, so /metrics exposed a permanent 0 that looked like a
    // real signal. Do NOT redeclare until the tokenizer-deviation pipeline
    // (AH2) actually computes and reports a value; a dead gauge is worse than
    // no gauge (audit EI6 "禁止声明了就当存在").

    registry.MustRegister(
        requestsTotal, requestDuration, tokensTotal, genAITokensTotal,
        routeDecisions, circuitBreakerState, circuitBreakerTrips,
        canaryRouted,
        hwMemoryUsedRatio, hwSwapUsedBytes, hwSwapPageInRate, hwSwapPageOutRate,
        hwGPUDeviceUtilization, hwGPURendererUtilization, hwGPUTilerUtilization,
        hwGPUMemoryInUseBytes, hwGPUMemoryAllocBytes,
        hwMLXActiveMemoryBytes, hwMLXModelsLoaded, hwMLXInferenceQueueDepth,
        hwCollectionErrors, configVersion, inFlightRequests,
        requestTTFT, requestTPOT,
        classifierLatency, classifierSLOBreaches,
        shellHeartbeatDenied,
        authInvalidKey,
        otelErrors,
        persistEnqueued, persistWritten, persistDropped,
        fairDispatchRejections, fairShadowDivergence, fairQueueWaiters, fairQueueOccupied,
        governorMemoryTier,
    )
}

func Handler() http.Handler {
    return promhttp.HandlerFor(registry, promhttp.HandlerOpts{})
}

func RecordRequest(backend, model, status string) {
    requestsTotal.WithLabelValues(backend, model, status).Inc()
    totalRequests.Add(1)
    if backend == "local" {
        localRequests.Add(1)
        if status == "success" {
            localSuccesses.Add(1)
        } else if status == "error" {
            localFailures.Add(1)
        }
    } else {
        cloudRequests.Add(1)
        if status == "success" {
            cloudSuccesses.Add(1)
        } else if status == "error" {
            cloudFailures.Add(1)
        }
    }
}

func RecordDuration(backend, model string, seconds float64) {
    requestDuration.WithLabelValues(backend, model).Observe(seconds)
}

// RecordLatencyMetrics observes the TTFT/TPOT histograms (plan §5.2). tpot
// is 0 for non-stream requests and is skipped — an absent observation beats
// a misleading 0 in the histogram.
func RecordLatencyMetrics(backend, model string, ttftSec, tpotSec float64) {
    if ttftSec > 0 {
        requestTTFT.WithLabelValues(backend, model).Observe(ttftSec)
    }
    if tpotSec > 0 {
        requestTPOT.WithLabelValues(backend, model).Observe(tpotSec)
    }
}

func RecordTokens(direction, backend string, count int) {
    tokensTotal.WithLabelValues(direction, backend).Add(float64(count))
}

// GenAISystemForBackend maps a routing backend to the OpenTelemetry
// gen_ai.system attribute value (#898): the inference system the tokens were
// processed by, in the semconv provider vocabulary where one exists.
func GenAISystemForBackend(backend string) string {
    switch backend {
    case "local":
        return "fusion-mlx"
    case "cluster":
        return "fusion-cluster"
    default:
        return backend
    }
}

// RecordGenAITokens counts tokens under the OpenTelemetry GenAI
// semantic-convention attributes (#898): gen_ai.system, gen_ai.request.model
// and gen_ai.token.type (input|output). Non-positive counts are skipped —
// an absent series beats a misleading 0, mirroring the TTFT/TPOT rule.
func RecordGenAITokens(system, model, tokenType string, count int) {
    if count <= 0 {
        return
    }
    genAITokensTotal.WithLabelValues(system, model, tokenType).Add(float64(count))
}

func RecordRouteDecision(backend, reason string) {
    routeDecisions.WithLabelValues(backend, reason).Inc()
}

func RecordCircuitBreakerTrip(backend, reason string) {
    circuitBreakerTrips.WithLabelValues(backend, reason).Inc()
}

// RecordHalfOpenProbeDenied counts a local decision diverted at the
// dispatch-time admission gate because the half-open probe slot was already
// taken (#535).
func RecordHalfOpenProbeDenied(backend, breakerState string) {
    halfOpenProbeDenied.WithLabelValues(backend, breakerState).Inc()
}

// RecordShellHeartbeatDenied counts every heartbeat denial (#281). The WARN
// log is throttled per (id, reason) but this counter is not — a permanently
// misconfigured module stays visible in /metrics.
func RecordShellHeartbeatDenied(moduleID, reason string) {
    shellHeartbeatDenied.WithLabelValues(moduleID, reason).Inc()
}

// RecordAuthInvalidKey counts an invalid-key rejection by hash prefix (#282).
// The prefix (8 hex chars) identifies the key family, never the key itself —
// a recurring label value pinpoints a client stuck on a rotated key.
func RecordAuthInvalidKey(hashPrefix string) {
    authInvalidKey.WithLabelValues(hashPrefix).Inc()
}

// RecordOtelError counts an OTel internal error (mostly failed export
// batches when no collector listens, #283). The log line is throttled to
// 1 per 5m per distinct error; this counter is not throttled.
func RecordOtelError() {
    otelErrors.Inc()
}

// RecordPersistEnqueued/Written/Dropped track the persistence pipeline
// (plan §4.2). dropped > 0 under load = PG outage or undersized queue.
func RecordPersistEnqueued() { persistEnqueued.Inc() }
func RecordPersistWritten()  { persistWritten.Inc() }
func RecordPersistDropped()  { persistDropped.Inc() }

// RecordFairDispatchRejection counts a fair local dispatch rejection by its
// bounded reason class (#847).
func RecordFairDispatchRejection(reason string) {
    fairDispatchRejections.WithLabelValues(reason).Inc()
}

// RecordFairShadowDivergence counts one shadow dispatch where the weighted
// fair pick differed from the FCFS head (#847).
func RecordFairShadowDivergence() { fairShadowDivergence.Inc() }

// SetFairQueueGauges publishes queue depth/occupancy for the given mode;
// empty mode (feature disabled) zeroes both mode gauges so no stale value
// lingers after a disable or mode flip.
func SetFairQueueGauges(mode string, waiters, occupied float64) {
    if mode != "shadow" && mode != "enforced" {
        fairQueueWaiters.WithLabelValues("shadow").Set(0)
        fairQueueOccupied.WithLabelValues("shadow").Set(0)
        fairQueueWaiters.WithLabelValues("enforced").Set(0)
        fairQueueOccupied.WithLabelValues("enforced").Set(0)
        return
    }
    fairQueueWaiters.WithLabelValues(mode).Set(waiters)
    fairQueueOccupied.WithLabelValues(mode).Set(occupied)
}

func UpdateCircuitBreakerState(backend string, state int) {
    circuitBreakerState.WithLabelValues(backend).Set(float64(state))
}

// CanaryRoutedTotal (#836): one canary sampling outcome — variant is
// "sampled" | "sticky" | "stable" ("stable" only counted when a sticky key
// was present so pure anonymous traffic does not double-count volume).
func CanaryRoutedTotal(model, variant string) {
    canaryRouted.WithLabelValues(model, variant).Inc()
}

func UpdateHardwareMetrics(
    memRatio float64,
    swapUsed, swapPageInRate, swapPageOutRate uint64,
    gpuDeviceUtil, gpuRendererUtil, gpuTilerUtil float64,
    gpuInUseMem, gpuAllocMem uint64,
    mlxActiveMem uint64,
    mlxModelsLoaded, mlxQueueDepth int,
) {
    hwMemoryUsedRatio.Set(memRatio)
    hwSwapUsedBytes.Set(float64(swapUsed))
    hwSwapPageInRate.Set(float64(swapPageInRate))
    hwSwapPageOutRate.Set(float64(swapPageOutRate))
    hwGPUDeviceUtilization.Set(gpuDeviceUtil)
    hwGPURendererUtilization.Set(gpuRendererUtil)
    hwGPUTilerUtilization.Set(gpuTilerUtil)
    hwGPUMemoryInUseBytes.Set(float64(gpuInUseMem))
    hwGPUMemoryAllocBytes.Set(float64(gpuAllocMem))
    hwMLXActiveMemoryBytes.Set(float64(mlxActiveMem))
    hwMLXModelsLoaded.Set(float64(mlxModelsLoaded))
    hwMLXInferenceQueueDepth.Set(float64(mlxQueueDepth))
}

func RecordCollectionError(source string) {
    hwCollectionErrors.WithLabelValues(source).Inc()
}

// governorMemoryTier publishes the #952 MemoryGovernor tier (0=L0 GREEN
// .. 3=L3 RED). A single value gauge — consumers read the number.
var governorMemoryTier = prometheus.NewGauge(prometheus.GaugeOpts{
    Name: "fusion_gateway_governor_memory_tier",
    Help: "MemoryGovernor tier (0=L0 GREEN, 1=L1 YELLOW, 2=L2 ORANGE, 3=L3 RED)",
})

func SetGovernorTier(tier int) {
    governorMemoryTier.Set(float64(tier))
}

func UpdateConfigVersion(ver uint64) {
    configVersion.Set(float64(ver))
}

func UpdateInFlight(backend string, count int64) {
    inFlightRequests.WithLabelValues(backend).Set(float64(count))
}

// RecordClassifierLatency records the intent classifier round-trip latency
// (#204). source is the classifier tag ("laya", "laya_fallback",
// "laya_trivial", "llm", "router_light").
func RecordClassifierLatency(source string, seconds float64) {
    classifierLatency.WithLabelValues(source).Observe(seconds)
}

// RecordClassifierSLOBreach increments the SLO breach counter when the
// classifier latency exceeds the 15ms threshold (#204).
func RecordClassifierSLOBreach(source string) {
    classifierSLOBreaches.WithLabelValues(source).Inc()
}

// ClassifierSLOBreachValue returns the current SLO breach count for a source.
// Test helper — lets cross-package tests verify classifyAndLog recorded a
// breach without scraping the /metrics HTTP endpoint.
func ClassifierSLOBreachValue(source string) float64 {
    mfs, err := registry.Gather()
    if err != nil {
        return 0
    }
    for _, mf := range mfs {
        if mf.GetName() != "fusion_gateway_classifier_slo_breach_total" {
            continue
        }
        for _, m := range mf.GetMetric() {
            var match bool
            for _, l := range m.GetLabel() {
                if l.GetName() == "source" && l.GetValue() == source {
                    match = true
                    break
                }
            }
            if match {
                return m.GetCounter().GetValue()
            }
        }
    }
    return 0
}

func IncrCloudInFlight() {
    cur := cloudInFlight.Add(1)
    inFlightRequests.WithLabelValues("cloud").Set(float64(cur))
}

func DecrCloudInFlight() {
    cur := cloudInFlight.Add(-1)
    if cur < 0 {
        cur = 0
        cloudInFlight.Store(0)
    }
    inFlightRequests.WithLabelValues("cloud").Set(float64(cur))
}

func CloudInFlight() int64 {
    return cloudInFlight.Load()
}

func Stats() (total, local, cloud int64) {
    return totalRequests.Load(), localRequests.Load(), cloudRequests.Load()
}

func SuccessRate(backend string) float64 {
    if backend == "local" {
        s, f := localSuccesses.Load(), localFailures.Load()
        total := s + f
        if total == 0 {
            return 1.0
        }
        return float64(s) / float64(total)
    }
    s, f := cloudSuccesses.Load(), cloudFailures.Load()
    total := s + f
    if total == 0 {
        return 1.0
    }
    return float64(s) / float64(total)
}
