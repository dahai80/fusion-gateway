package hardware

import (
    "time"
)

type HardwareMetrics struct {
    CollectTime     time.Time
    CollectionError error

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

    // SpecMetrics (#752 R3): speculative-decode telemetry series scraped from
    // fusion-mlx /metrics — every dspark_serve_* / inkling2_serve_* metric
    // summed across label sets, name -> value. Nil/empty when spec decoding
    // is inactive or the local engine does not expose the series.
    SpecMetrics map[string]float64
}
