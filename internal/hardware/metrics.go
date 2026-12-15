package hardware

import (
    "time"
)

const (
    TelemetrySourceHTTP         = "http_poll"
    TelemetrySourceSHM          = "shm"
    TelemetrySourceStaleFallback = "stale_fallback"
)

type HardwareMetrics struct {
    CollectTime     time.Time
    CollectionError error
    TelemetrySource string

    // System memory (gopsutil - reliable)
    TotalMemory     uint64
    UsedMemory      uint64
    MemoryUsedRatio float64

    // Swap (gopsutil capacity + vm.stat page rate)
    SwapTotal      uint64
    SwapUsed       uint64
    SwapPageInRate uint64
    SwapPageOutRate uint64

    // GPU (IOKit AGXAccelerator, ebitengine/purego zero CGo)
    GPUDeviceUtilization   float64
    GPURendererUtilization float64
    GPUTilerUtilization    float64
    GPUAllocMemory         uint64
    GPUInUseMemory         uint64
    GPUCoreCount           int

    // MLX application metrics (fusion-mlx /metrics)
    MLXActiveMemory        uint64
    MLXModelsLoaded        int
    MLXRequestsTotal       uint64
    MLXInferenceQueueDepth int
    // RFC-012 stage 3 (#805): local congestion signals — scheduler waiting
    // queue depth (summed across models) and worst TTFT p95 (max across
    // model series). Zero when fusion-mlx does not expose the series.
    MLXRequestsWaiting int
    MLXTTFTP95Seconds  float64
    // Training-active gauge (fusion-mlx#1943, consumes gateway#805 follow-up):
    // true while a trainer job holds the engine. False when fusion-mlx does
    // not yet expose the series, so pre-gauge engines keep current behavior.
    MLXTrainingActive bool

    // #825 routing-signal gauges (fusion-mlx#1958 exports). All zero-value
    // when the running fusion-mlx does not yet expose the series — every
    // consumer treats zero as "no opinion" so older engines keep current
    // routing behavior.
    // MLXPrefixHitRate: worst-case (max) prefix-cache hit rate across engine
    // series. Consumed by the #825 affinity arm only above a threshold.
    MLXPrefixHitRate float64
    // Metal wired/peak residency (max across series) — #826 estimator input.
    MLXMetalPeakBytes  uint64
    MLXMetalWiredBytes uint64
    // Summed queued prompt tokens (waiting + prefilling) — queue pressure.
    MLXQueuedPromptTokens uint64
    // Free hot KV blocks (min across series; 0 = absent or exhausted —
    // consumers must not distinguish, the #826 admission arm relies on
    // memory_pressure_level instead).
    MLXKVHotBlocksFree uint64
    // Worst head-of-line wait in ms (max across series).
    MLXHeadOfLineWaitMS float64
    MLXHeadOfLineWaitP50MS float64
    MLXHeadOfLineWaitP95MS float64
    MLXHeadroomBytes      uint64
    MLXKVColdTierBytes    uint64
    MLXRunningBatch       int
    MLXMaxBatch           int
    // Engine memory-pressure verdict: 0 normal/absent, 1 elevated, 2
    // critical (one-hot series fusion_mlx_memory_pressure_level{level=...}).
    MLXMemoryPressureLevel int

    // SpecMetrics (#752 R3): speculative-decode telemetry series scraped from
    // fusion-mlx /metrics — every dspark_serve_* / inkling2_serve_* metric
    // summed across label sets, name -> value. Nil/empty when spec decoding
    // is inactive or the local engine does not expose the series.
    SpecMetrics map[string]float64
}
