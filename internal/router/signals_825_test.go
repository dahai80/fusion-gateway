package router

// #825 tests: each signal flips the decision in isolation, hysteresis does
// not flap inside the band, and disabled/absent-gauge paths are no-ops.

import (
    "testing"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/hardware"
)

func signalsSnapshot(t *testing.T) *config.ConfigSnapshot {
    t.Helper()
    cfg := rfcSnapshot(t)
    cfg.Config.Routing.Signals = config.SignalsConfig{
        Enabled:            true,
        PrefixHitRatio:     0.6,
        QueuedPromptTokens: 1000,
        HeadOfLineWaitMS:   200,
    }
    return cfg
}

// Test825_PressureCriticalRefusesLocal: the engine's own CRITICAL verdict
// refuses new local work for both traffic classes.
func Test825_PressureCriticalRefusesLocal(t *testing.T) {
    cfg := signalsSnapshot(t)
    hw := hardware.NewCollector(&cfg.Config.Hardware)
    e := NewEngine(cfg, hw)
    e.SetLocalReady(true)
    hw.SetLatestForTest(hardware.HardwareMetrics{MLXMemoryPressureLevel: 2})

    dec := e.Decide(rfcCtx(cfg, 100, 10), &RouteRequest{Model: "test-model"})
    if dec == nil || dec.Backend != CloudBackend || dec.Reason != "local_mem_pressure_offload" {
        t.Fatalf("critical pressure must divert, got %+v", dec)
    }
    found := false
    for _, r := range dec.Receipt {
        if r.Candidate == "local" && r.Verdict == "rejected" && r.Reason == "local_mem_pressure_offload" {
            found = true
        }
    }
    if !found {
        t.Fatalf("receipt missing local rejection: %+v", dec.Receipt)
    }
}

// Test825_QueueSpillBatchFirst: batch traffic spills at the base threshold;
// interactive survives at 1x (no elevated pressure) and spills at 2x.
func Test825_QueueSpillBatchFirst(t *testing.T) {
    cfg := signalsSnapshot(t)
    hw := hardware.NewCollector(&cfg.Config.Hardware)
    e := NewEngine(cfg, hw)
    e.SetLocalReady(true)
    hw.SetLatestForTest(hardware.HardwareMetrics{MLXQueuedPromptTokens: 1200, MLXHeadOfLineWaitMS: 300})

    batch := e.Decide(rfcCtx(cfg, 100, 10), &RouteRequest{Model: "test-model", RequestClass: "batch"})
    if batch == nil || batch.Backend != CloudBackend || batch.Reason != "queue_sla_spillover" {
        t.Fatalf("batch must spill at base threshold, got %+v", batch)
    }

    inter := e.Decide(rfcCtx(cfg, 100, 10), &RouteRequest{Model: "test-model"})
    if inter == nil || inter.Backend != LocalBackend {
        t.Fatalf("interactive must keep local slots at 1x, got %+v", inter)
    }

    hw.SetLatestForTest(hardware.HardwareMetrics{MLXQueuedPromptTokens: 2100, MLXHeadOfLineWaitMS: 300})
    inter = e.Decide(rfcCtx(cfg, 100, 10), &RouteRequest{Model: "test-model"})
    if inter == nil || inter.Backend != CloudBackend || inter.Reason != "queue_sla_spillover" {
        t.Fatalf("interactive must spill at 2x, got %+v", inter)
    }
}

// Test825_QueueOneSignalOnlyIsNoise: queued tokens over threshold without
// head-of-line wait (or vice versa) must NOT spill.
func Test825_QueueOneSignalOnlyIsNoise(t *testing.T) {
    cfg := signalsSnapshot(t)
    hw := hardware.NewCollector(&cfg.Config.Hardware)
    e := NewEngine(cfg, hw)
    e.SetLocalReady(true)
    hw.SetLatestForTest(hardware.HardwareMetrics{MLXQueuedPromptTokens: 5000})
    dec := e.Decide(rfcCtx(cfg, 100, 10), &RouteRequest{Model: "test-model", RequestClass: "batch"})
    if dec == nil || dec.Backend != LocalBackend {
        t.Fatalf("queued tokens alone must not spill, got %+v", dec)
    }
    hw.SetLatestForTest(hardware.HardwareMetrics{MLXHeadOfLineWaitMS: 900})
    dec = e.Decide(rfcCtx(cfg, 100, 10), &RouteRequest{Model: "test-model", RequestClass: "batch"})
    if dec == nil || dec.Backend != LocalBackend {
        t.Fatalf("wait alone must not spill, got %+v", dec)
    }
}

// Test825_PrefixAffinityBeatsRatio: warm prefix under NORMAL pressure pins
// local over the P4.5 ratio divert; elevated pressure removes the bonus.
func Test825_PrefixAffinityBeatsRatio(t *testing.T) {
    cfg := signalsSnapshot(t)
    cfg.Config.Routing.OutputInputRatioThreshold = 2 // ratio 5 would divert
    hw := hardware.NewCollector(&cfg.Config.Hardware)
    e := NewEngine(cfg, hw)
    e.SetLocalReady(true)
    hw.SetLatestForTest(hardware.HardwareMetrics{MLXPrefixHitRate: 0.8})

    dec := e.Decide(rfcCtx(cfg, 100, 500), &RouteRequest{Model: "test-model"})
    if dec == nil || dec.Backend != LocalBackend || dec.Reason != "local_kv_hit" {
        t.Fatalf("warm prefix must pin local, got %+v", dec)
    }

    // Control: cold cache falls through to the ratio divert.
    hw.SetLatestForTest(hardware.HardwareMetrics{MLXPrefixHitRate: 0.1})
    dec = e.Decide(rfcCtx(cfg, 100, 500), &RouteRequest{Model: "test-model"})
    if dec == nil || dec.Backend != CloudBackend || dec.Reason != "output_input_ratio_exceeded" {
        t.Fatalf("cold cache must keep the ratio divert, got %+v", dec)
    }

    // Elevated pressure: never fight the memory guard.
    hw.SetLatestForTest(hardware.HardwareMetrics{MLXPrefixHitRate: 0.8, MLXMemoryPressureLevel: 1})
    dec = e.Decide(rfcCtx(cfg, 100, 500), &RouteRequest{Model: "test-model"})
    if dec == nil || dec.Backend != CloudBackend {
        t.Fatalf("elevated pressure must remove the affinity bonus, got %+v", dec)
    }
}

// Test825_SignalsDisabledNoOp: routing.signals disabled ignores the gauges.
func Test825_SignalsDisabledNoOp(t *testing.T) {
    cfg := rfcSnapshot(t)
    hw := hardware.NewCollector(&cfg.Config.Hardware)
    e := NewEngine(cfg, hw)
    e.SetLocalReady(true)
    hw.SetLatestForTest(hardware.HardwareMetrics{MLXMemoryPressureLevel: 2, MLXQueuedPromptTokens: 99999, MLXHeadOfLineWaitMS: 9999})
    dec := e.Decide(rfcCtx(cfg, 100, 10), &RouteRequest{Model: "test-model", RequestClass: "batch"})
    if dec == nil || dec.Backend != LocalBackend {
        t.Fatalf("disabled signals must be a no-op, got %+v", dec)
    }
}

// Test825_HysteresisNoFlap: crossing enter then oscillating inside the band
// keeps the sticky offload held; only falling to the exit ratio releases.
// Exercised through the P1 helper directly — the full Decide path also trips
// the local breaker on memory_overload, which would mask the sticky state.
func Test825_HysteresisNoFlap(t *testing.T) {
    cfg := defaultTestSnapshot()
    cfg.Config.Routing.LocalPriority.MaxSystemMemoryRatio = 0.82
    cfg.Config.Routing.Hysteresis = config.HysteresisConfig{
        Enabled:               true,
        SystemMemoryExitRatio: 0.74,
    }
    hw := hardware.NewCollector(&cfg.Config.Hardware)
    e := NewEngine(cfg, hw)

    offload := func(r float64) bool { return e.systemMemoryOffload(r, cfg) }

    if !offload(0.85) {
        t.Fatalf("over enter must offload")
    }
    // Oscillate inside the band — sticky offload must hold.
    for _, r := range []float64{0.80, 0.76, 0.80, 0.75} {
        if !offload(r) {
            t.Fatalf("inside band must stay offloaded (ratio %v)", r)
        }
    }
    if offload(0.74) {
        t.Fatalf("at exit ratio must release")
    }
    if offload(0.80) {
        t.Fatalf("below enter after release must stay local")
    }
}

// Test825_HysteresisDisabledLegacy: without hysteresis the helper is the
// single-threshold legacy comparison — no sticky state.
func Test825_HysteresisDisabledLegacy(t *testing.T) {
    cfg := defaultTestSnapshot()
    cfg.Config.Routing.LocalPriority.MaxSystemMemoryRatio = 0.82
    hw := hardware.NewCollector(&cfg.Config.Hardware)
    e := NewEngine(cfg, hw)

    if !e.systemMemoryOffload(0.85, cfg) {
        t.Fatalf("over enter must offload")
    }
    if e.systemMemoryOffload(0.80, cfg) {
        t.Fatalf("legacy below-threshold must resume local immediately")
    }
    if !e.systemMemoryOffload(0.83, cfg) {
        t.Fatalf("over enter must offload again (no stale state)")
    }
}
