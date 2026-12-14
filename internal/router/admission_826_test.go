package router

// #826 tests: KV footprint estimator matches the mlx formula, low headroom
// rejects local, prefix affinity converges same-prefix sessions and evicts
// under cap, and both features are gated off by default.

import (
    "testing"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/hardware"
)

// mlxMemoryMonitorFormula is the reference implementation ported verbatim
// from fusion-mlx memory_monitor.estimate_prompt_kv_bytes (#1957 consumer):
//
//	return int(2 * layers * new_tokens * kv_heads * head_dim * dtype_size)
//
// Tolerance: exact integer equality (single formula, two consumers). The
// chunked-prefill transient SDPA term is intentionally not modeled — it is
// per-chunk (bounded by the prefill step size) and covered by the safety
// margin.
func mlxMemoryMonitorFormula(layers, tokens, kvHeads, headDim, dtypeSize int) uint64 {
    return uint64(2 * layers * tokens * kvHeads * headDim * dtypeSize)
}

func Test826_EstimatorMatchesMLXFormula(t *testing.T) {
    // Qwen3.5-4B-MLX-4bit geometry: 36 full-attention layers, 8 KV heads,
    // head_dim 128, fp16 (dtype 2).
    g := config.KvGeometryConfig{KvLayers: 36, KvHeads: 8, HeadDim: 128, DtypeBytes: 2}
    for _, tokens := range []int{1, 512, 8192, 32768, 65536} {
        want := mlxMemoryMonitorFormula(36, tokens, 8, 128, 2)
        got := estimatedKVFootprint(g, tokens, 0)
        if got != want {
            t.Fatalf("tokens=%d: estimator %d != mlx formula %d (tolerance 0)", tokens, got, want)
        }
    }
    // prompt + output accumulate like mlx new_tokens.
    if got := estimatedKVFootprint(g, 8000, 4000); got != mlxMemoryMonitorFormula(36, 12000, 8, 128, 2) {
        t.Fatalf("prompt+output accumulation mismatch")
    }
    // Zero geometry = no opinion.
    if got := estimatedKVFootprint(config.KvGeometryConfig{}, 4096, 0); got != 0 {
        t.Fatalf("zero geometry must yield no opinion, got %d", got)
    }
}

func admissionSnapshot(t *testing.T) *config.ConfigSnapshot {
    t.Helper()
    cfg := rfcSnapshot(t)
    cfg.Config.Routing.AdmissionV2 = config.AdmissionV2Config{
        Enabled:           true,
        SafetyMarginBytes: 1 << 30,
        KvGeometry: map[string]config.KvGeometryConfig{
            "test-model": {KvLayers: 36, KvHeads: 8, HeadDim: 128, DtypeBytes: 2},
        },
    }
    return cfg
}

// Test826_LongContextRejectedUnderLowHeadroom: 32K tokens at 147456
// bytes/token (~4.6GiB) does not fit 5GiB headroom minus 1GiB margin.
func Test826_LongContextRejectedUnderLowHeadroom(t *testing.T) {
    cfg := admissionSnapshot(t)
    hw := hardware.NewCollector(&cfg.Config.Hardware)
    e := NewEngine(cfg, hw)
    e.SetLocalReady(true)
    gpuAlloc := uint64(8) << 30
    hw.SetLatestForTest(hardware.HardwareMetrics{GPUAllocMemory: gpuAlloc, GPUInUseMemory: gpuAlloc - (5 << 30)})

    dec := e.Decide(rfcCtx(cfg, 32768, 4096), &RouteRequest{Model: "test-model"})
    if dec == nil || dec.Backend != CloudBackend || dec.Reason != "kv_footprint_exceeded" {
        t.Fatalf("footprint over headroom must divert, got %+v", dec)
    }
    found := false
    for _, r := range dec.Receipt {
        if r.Candidate == "local" && r.Verdict == "rejected" && r.Reason == "kv_footprint_exceeded" {
            found = true
        }
    }
    if !found {
        t.Fatalf("receipt missing local rejection: %+v", dec.Receipt)
    }
}

// Test826_SmallRequestFits: a 1K-token request fits comfortably and keeps
// the normal local path.
func Test826_SmallRequestFits(t *testing.T) {
    cfg := admissionSnapshot(t)
    hw := hardware.NewCollector(&cfg.Config.Hardware)
    e := NewEngine(cfg, hw)
    e.SetLocalReady(true)
    gpuAlloc := uint64(8) << 30
    hw.SetLatestForTest(hardware.HardwareMetrics{GPUAllocMemory: gpuAlloc, GPUInUseMemory: gpuAlloc - (5 << 30)})

    dec := e.Decide(rfcCtx(cfg, 1024, 256), &RouteRequest{Model: "test-model"})
    if dec == nil || dec.Backend != LocalBackend {
        t.Fatalf("fitting footprint must stay local, got %+v", dec)
    }
}

// Test826_UnknownModelNoOp: no kv_geometry entry = current behavior.
func Test826_UnknownModelNoOp(t *testing.T) {
    cfg := admissionSnapshot(t)
    hw := hardware.NewCollector(&cfg.Config.Hardware)
    e := NewEngine(cfg, hw)
    e.SetLocalReady(true)
    gpuAlloc := uint64(8) << 30
    hw.SetLatestForTest(hardware.HardwareMetrics{GPUAllocMemory: gpuAlloc, GPUInUseMemory: 1 << 30})

    dec := e.Decide(rfcCtx(cfg, 32768, 4096), &RouteRequest{Model: "other-model"})
    if dec == nil || dec.Backend != LocalBackend {
        t.Fatalf("model without geometry must be a no-op, got %+v", dec)
    }
}

// Test826_AdmissionDisabledNoOp: gate off = byte-identical legacy.
func Test826_AdmissionDisabledNoOp(t *testing.T) {
    cfg := rfcSnapshot(t) // AdmissionV2 disabled
    hw := hardware.NewCollector(&cfg.Config.Hardware)
    e := NewEngine(cfg, hw)
    e.SetLocalReady(true)
    // Headroom must also clear the P2.5 gpu_memory_low guard (>80% free).
    gpuAlloc := uint64(8) << 30
    hw.SetLatestForTest(hardware.HardwareMetrics{GPUAllocMemory: gpuAlloc, GPUInUseMemory: 1 << 30})

    dec := e.Decide(rfcCtx(cfg, 32768, 4096), &RouteRequest{Model: "test-model"})
    if dec == nil || dec.Backend != LocalBackend {
        t.Fatalf("disabled admission_v2 must be a no-op, got %+v", dec)
    }
}

func Test826_PrefixAffinityConverges(t *testing.T) {
    cfg := rfcSnapshot(t)
    cfg.Config.Routing.PrefixAffinity = config.PrefixAffinityConfig{Enabled: true, MinHits: 2, TTLSeconds: 3600, MaxEntries: 4096}
    hw := hardware.NewCollector(&cfg.Config.Hardware)
    e := NewEngine(cfg, hw)
    e.SetLocalReady(true)

    // First observation: no pin (single observation is not affinity).
    dec := e.Decide(rfcCtx(cfg, 100, 500), &RouteRequest{Model: "test-model", PrefixHash: "aa11"})
    if dec == nil || dec.Reason != "output_input_ratio_exceeded" {
        t.Fatalf("first observation must not pin, got %+v", dec)
    }
    // Same prompt head from a different session: pin.
    dec = e.Decide(rfcCtx(cfg, 100, 500), &RouteRequest{Model: "test-model", PrefixHash: "aa11"})
    if dec == nil || dec.Backend != LocalBackend || dec.Reason != "local_prefix_affinity" {
        t.Fatalf("repeat prefix must pin local, got %+v", dec)
    }
    // Distinct prefix does not inherit the bonus.
    dec = e.Decide(rfcCtx(cfg, 100, 500), &RouteRequest{Model: "test-model", PrefixHash: "bb22"})
    if dec == nil || dec.Reason != "output_input_ratio_exceeded" {
        t.Fatalf("distinct prefix must not inherit the pin, got %+v", dec)
    }
    // Elevated pressure removes the pin.
    cfg.Config.Routing.PrefixAffinity.Enabled = true
    hw.SetLatestForTest(hardware.HardwareMetrics{MLXMemoryPressureLevel: 1})
    dec = e.Decide(rfcCtx(cfg, 100, 500), &RouteRequest{Model: "test-model", PrefixHash: "aa11"})
    if dec == nil || dec.Reason == "local_prefix_affinity" {
        t.Fatalf("elevated pressure must remove the pin, got %+v", dec)
    }
}

// Test826_PrefixAffinityCapEviction: entries beyond the cap evict oldest.
func Test826_PrefixAffinityCapEviction(t *testing.T) {
    p := newPrefixAffinityState(config.PrefixAffinityConfig{Enabled: true, MinHits: 2, TTLSeconds: 3600, MaxEntries: 8})
    for i := 0; i < 20; i++ {
        p.observe(string(rune('a'+i)) + "-hash")
    }
    p.mu.Lock()
    n := len(p.entries)
    p.mu.Unlock()
    if n > 8 {
        t.Fatalf("map must stay under cap, got %d", n)
    }
    // Oldest entries evicted: re-observing the very first hash restarts at
    // hits=1 (not warm).
    if p.observe("a-hash") {
        t.Fatalf("evicted prefix must restart cold")
    }
}

func Test826_PrefixAffinityDisabledNoOp(t *testing.T) {
    cfg := rfcSnapshot(t) // PrefixAffinity disabled
    hw := hardware.NewCollector(&cfg.Config.Hardware)
    e := NewEngine(cfg, hw)
    e.SetLocalReady(true)
    dec := e.Decide(rfcCtx(cfg, 100, 500), &RouteRequest{Model: "test-model", PrefixHash: "cc33"})
    if dec == nil || dec.Reason != "output_input_ratio_exceeded" {
        t.Fatalf("disabled prefix affinity must be a no-op, got %+v", dec)
    }
}
