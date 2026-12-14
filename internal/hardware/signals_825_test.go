package hardware

// #825: parse tests for the routing-signal gauges — each new field flips
// its metric in isolation, and an absent series leaves the zero value
// (older fusion-mlx binaries keep current routing behavior).

import "testing"

func Test825_ParseSignalGauges(t *testing.T) {
    input := `# HELP fusion_mlx_prefix_cache_hit_rate hit rate
# TYPE fusion_mlx_prefix_cache_hit_rate gauge
fusion_mlx_prefix_cache_hit_rate{engine="m1"} 0.42
fusion_mlx_prefix_cache_hit_rate{engine="m2"} 0.87
fusion_mlx_metal_peak_bytes 123456789
fusion_mlx_metal_wired_bytes 22222222
fusion_mlx_queued_prompt_tokens{engine="m1"} 300
fusion_mlx_queued_prompt_tokens{engine="m2"} 500
fusion_mlx_kv_hot_blocks_free{engine="m1"} 900
fusion_mlx_kv_hot_blocks_free{engine="m2"} 400
fusion_mlx_head_of_line_wait_ms{engine="m1"} 120.5
fusion_mlx_head_of_line_wait_ms{engine="m2"} 340.75
fusion_mlx_memory_pressure_level{level="normal"} 0
fusion_mlx_memory_pressure_level{level="elevated"} 0
fusion_mlx_memory_pressure_level{level="critical"} 1
`
    m := &HardwareMetrics{}
    parsePrometheusMetrics(input, m)

    if m.MLXPrefixHitRate != 0.87 {
        t.Fatalf("prefix hit rate must take max across series, got %v", m.MLXPrefixHitRate)
    }
    if m.MLXMetalPeakBytes != 123456789 || m.MLXMetalWiredBytes != 22222222 {
        t.Fatalf("metal bytes mismatch: peak=%d wired=%d", m.MLXMetalPeakBytes, m.MLXMetalWiredBytes)
    }
    if m.MLXQueuedPromptTokens != 800 {
        t.Fatalf("queued prompt tokens must sum across series, got %d", m.MLXQueuedPromptTokens)
    }
    if m.MLXKVHotBlocksFree != 400 {
        t.Fatalf("kv hot blocks free must take min across series, got %d", m.MLXKVHotBlocksFree)
    }
    if m.MLXHeadOfLineWaitMS != 340.75 {
        t.Fatalf("head-of-line wait must take max across series, got %v", m.MLXHeadOfLineWaitMS)
    }
    if m.MLXMemoryPressureLevel != 2 {
        t.Fatalf("pressure level must read the active critical label, got %d", m.MLXMemoryPressureLevel)
    }
}

func Test825_ParseElevatedPressure(t *testing.T) {
    input := "fusion_mlx_memory_pressure_level{level=\"normal\"} 0\n" +
        "fusion_mlx_memory_pressure_level{level=\"elevated\"} 1\n" +
        "fusion_mlx_memory_pressure_level{level=\"critical\"} 0\n"
    m := &HardwareMetrics{}
    parsePrometheusMetrics(input, m)
    if m.MLXMemoryPressureLevel != 1 {
        t.Fatalf("elevated level must parse as 1, got %d", m.MLXMemoryPressureLevel)
    }
}

func Test825_AbsentGaugesZeroValue(t *testing.T) {
    m := &HardwareMetrics{}
    parsePrometheusMetrics("fusion_mlx_models_loaded 2\n", m)
    if m.MLXPrefixHitRate != 0 || m.MLXMetalPeakBytes != 0 || m.MLXQueuedPromptTokens != 0 ||
        m.MLXKVHotBlocksFree != 0 || m.MLXHeadOfLineWaitMS != 0 || m.MLXMemoryPressureLevel != 0 {
        t.Fatalf("absent gauges must leave zero values: %+v", m)
    }
}
