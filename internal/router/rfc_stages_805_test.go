package router

// RFC-012 stages 2-4 (#805): warm-prefix affinity, local congestion
// divert, capability escalation, harness DEGRADE, and the 32-64K
// default-stay-local band. Mirrors the #800 test style: default snapshots,
// breaker trips instead of node surgery, receipts asserted by reason.

import (
    "context"
    "testing"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/hardware"
    "github.com/fusion-gateway/fusion-gateway/internal/tokenizer"
)

func rfcSnapshot(t *testing.T) *config.ConfigSnapshot {
    t.Helper()
    cfg := defaultTestSnapshot()
    cfg.Config.Routing.RFCStages.Enabled = true
    return cfg
}

func rfcCtx(cfg *config.ConfigSnapshot, input, output int) context.Context {
    budget := tokenizer.TokenBudget{InputTokens: input, PredictOutputTokens: output, TotalBudget: input + output}
    return tokenizer.WithTokenBudget(config.WithSnapshot(context.Background(), cfg), budget)
}

// Test805_WarmPrefixAffinityPinsLocal: a session whose last response
// reported a >8K warm KV prefix sticks to local even though the token
// budget would divert it to cloud; the receipt records the rejected cloud
// candidate.
func Test805_WarmPrefixAffinityPinsLocal(t *testing.T) {
    cfg := rfcSnapshot(t)
    cfg.Config.Routing.TokenThreshold = 100 // would divert at P3 without the stage
    hw := hardware.NewCollector(&cfg.Config.Hardware)
    e := NewEngine(cfg, hw)
    e.SetLocalReady(true)
    e.RecordWarmPrefix("space-1", "test-model", 9000)

    dec := e.Decide(rfcCtx(cfg, 5000, 100), &RouteRequest{Model: "test-model", SpaceID: "space-1"})
    if dec.Backend != LocalBackend || dec.Reason != "warm_prefix_affinity" {
        t.Fatalf("expected warm-prefix local pin, got %+v", dec)
    }
    found := false
    for _, r := range dec.Receipt {
        if r.Verdict == "rejected" && r.Candidate == "cloud" && r.Reason == "warm_prefix_affinity" {
            found = true
        }
    }
    if !found {
        t.Fatalf("receipt missing warm-prefix cloud rejection: %+v", dec.Receipt)
    }
}

// Test805_WarmPrefixBelowThresholdNoPin: a prefix at or below the 8K
// minimum does not pin — the legacy chain decides.
func Test805_WarmPrefixBelowThresholdNoPin(t *testing.T) {
    cfg := rfcSnapshot(t)
    hw := hardware.NewCollector(&cfg.Config.Hardware)
    e := NewEngine(cfg, hw)
    e.SetLocalReady(true)
    e.RecordWarmPrefix("space-2", "test-model", 8192) // == threshold, not above

    dec := e.Decide(rfcCtx(cfg, 100, 10), &RouteRequest{Model: "test-model", SpaceID: "space-2"})
    if dec.Reason == "warm_prefix_affinity" {
        t.Fatalf("prefix at threshold must not pin: %+v", dec)
    }
}

// Test805_CongestionQueueDiverts: fusion-mlx waiting depth at or above the
// cap diverts the request off local to cloud with a receipt entry.
func Test805_CongestionQueueDiverts(t *testing.T) {
    cfg := rfcSnapshot(t)
    hw := hardware.NewCollector(&cfg.Config.Hardware)
    hw.SetLatestForTest(hardware.HardwareMetrics{MLXRequestsWaiting: 10, MLXTTFTP95Seconds: 0.5})
    e := NewEngine(cfg, hw)
    e.SetLocalReady(true)

    dec := e.Decide(rfcCtx(cfg, 100, 10), &RouteRequest{Model: "test-model"})
    if dec.Backend != CloudBackend || dec.Reason != "local_congestion_queue" {
        t.Fatalf("expected congestion divert, got %+v", dec)
    }
}

// Test805_CongestionTTFTDiverts: TTFT p95 above the threshold diverts even
// with an empty queue.
func Test805_CongestionTTFTDiverts(t *testing.T) {
    cfg := rfcSnapshot(t)
    hw := hardware.NewCollector(&cfg.Config.Hardware)
    hw.SetLatestForTest(hardware.HardwareMetrics{MLXRequestsWaiting: 0, MLXTTFTP95Seconds: 6})
    e := NewEngine(cfg, hw)
    e.SetLocalReady(true)

    dec := e.Decide(rfcCtx(cfg, 100, 10), &RouteRequest{Model: "test-model"})
    if dec.Backend != CloudBackend || dec.Reason != "local_congestion_ttft" {
        t.Fatalf("expected TTFT congestion divert, got %+v", dec)
    }
}

// Test805_CongestionTrainingDiverts: the fusion_mlx_training_active gauge
// (fusion-mlx#1943) diverts on its own, and divert_on_training_active=false
// opts out.
func Test805_CongestionTrainingDiverts(t *testing.T) {
    cfg := rfcSnapshot(t)
    hw := hardware.NewCollector(&cfg.Config.Hardware)
    hw.SetLatestForTest(hardware.HardwareMetrics{MLXTrainingActive: true})
    e := NewEngine(cfg, hw)
    e.SetLocalReady(true)

    dec := e.Decide(rfcCtx(cfg, 100, 10), &RouteRequest{Model: "test-model"})
    if dec.Backend != CloudBackend || dec.Reason != "local_congestion_training" {
        t.Fatalf("expected training-active divert, got %+v", dec)
    }

    cfg.Config.Routing.RFCStages.DivertOnTrainingActive = false
    dec = e.Decide(rfcCtx(cfg, 100, 10), &RouteRequest{Model: "test-model"})
    if dec.Reason == "local_congestion_training" {
        t.Fatalf("opt-out must not divert on training gauge, got %+v", dec)
    }
}

// Test805_CapabilityEscalation: predicted context at or above 64K escalates
// to cloud; local is recorded as rejected in the receipt.
func Test805_CapabilityEscalation(t *testing.T) {
    cfg := rfcSnapshot(t)
    hw := hardware.NewCollector(&cfg.Config.Hardware)
    e := NewEngine(cfg, hw)
    e.SetLocalReady(true)

    dec := e.Decide(rfcCtx(cfg, 70000, 1000), &RouteRequest{Model: "test-model"})
    if dec.Backend != CloudBackend || dec.Reason != "context_capability_escalation" {
        t.Fatalf("expected capability escalation, got %+v", dec)
    }
}

// Test805_HarnessDegradeEscalation: a DEGRADE transition header escalates
// the request to cloud.
func Test805_HarnessDegradeEscalation(t *testing.T) {
    cfg := rfcSnapshot(t)
    hw := hardware.NewCollector(&cfg.Config.Hardware)
    e := NewEngine(cfg, hw)
    e.SetLocalReady(true)

    dec := e.Decide(rfcCtx(cfg, 100, 10), &RouteRequest{Model: "test-model", HarnessState: "degrade"})
    if dec.Backend != CloudBackend || dec.Reason != "harness_degrade_escalation" {
        t.Fatalf("expected DEGRADE escalation, got %+v", dec)
    }
}

// Test805_StayLocalBandSuppressesTokenBudget: a 32-64K context stays local
// even though it exceeds the token threshold — the band marker suppresses
// the P3 divert.
func Test805_StayLocalBandSuppressesTokenBudget(t *testing.T) {
    cfg := rfcSnapshot(t) // token_threshold 8000 default, band 32K-64K
    hw := hardware.NewCollector(&cfg.Config.Hardware)
    e := NewEngine(cfg, hw)
    e.SetLocalReady(true)

    dec := e.Decide(rfcCtx(cfg, 40000, 100), &RouteRequest{Model: "test-model"})
    if dec.Backend != LocalBackend {
        t.Fatalf("32-64K band must stay local, got %+v", dec)
    }
    if dec.Reason == "token_budget_exceeded" || dec.Reason == "context_capability_escalation" {
        t.Fatalf("band must suppress token-budget divert: %s", dec.Reason)
    }
}

// Test805_DefaultOffLegacyChain: with rfc_stages disabled (the default),
// the same inputs route exactly as the legacy chain — 70K context follows
// the token-budget divert, warm records are ignored.
func Test805_DefaultOffLegacyChain(t *testing.T) {
    cfg := defaultTestSnapshot()
    hw := hardware.NewCollector(&cfg.Config.Hardware)
    e := NewEngine(cfg, hw)
    e.SetLocalReady(true)
    e.RecordWarmPrefix("space-3", "test-model", 90000)

    dec := e.Decide(rfcCtx(cfg, 70000, 1000), &RouteRequest{Model: "test-model", SpaceID: "space-3"})
    if dec.Backend != CloudBackend || dec.Reason != "token_budget_exceeded" {
        t.Fatalf("feature off must keep legacy token-budget divert, got %+v", dec)
    }
}

// Test805_StagesRespectPrivacyZeroEgress: with a local_only pin, a stage
// cloud pick is still converted by the privacy gate — the request is
// rejected 429, never egresses (defense in depth).
func Test805_StagesRespectPrivacyZeroEgress(t *testing.T) {
    cfg := rfcSnapshot(t)
    cfg.Config.Routing.PrivacyConstraints.Enabled = true
    cfg.Config.Routing.PrivacyConstraints.AllowTrustedLAN = false
    hw := hardware.NewCollector(&cfg.Config.Hardware)
    e := NewEngine(cfg, hw)
    e.SetLocalReady(true)
    e.Trip("local", "test trip") // force the conversion to a reject

    ctx := pinCtx(rfcCtx(cfg, 70000, 1000), true, false)
    dec := e.Decide(ctx, &RouteRequest{Model: "test-model"})
    if dec.Backend == CloudBackend {
        t.Fatalf("stage pick escaped the privacy gate: %+v", dec)
    }
    if !dec.Rejected || dec.RejectStatus != 429 || dec.Reason != "privacy_no_allowed_backend" {
        t.Fatalf("expected privacy reject, got %+v", dec)
    }
}

// Test805_WarmTableBounded: the per-session warm-prefix table never grows
// past warmPrefixCap — at the cap it resets (disclosed coverage), never
// leaks.
func Test805_WarmTableBounded(t *testing.T) {
    cfg := rfcSnapshot(t)
    hw := hardware.NewCollector(&cfg.Config.Hardware)
    e := NewEngine(cfg, hw)
    for i := 0; i < warmPrefixCap+500; i++ {
        e.RecordWarmPrefix("space-"+string(rune(i%128)), "model-"+string(rune(i%97)), int64(i))
    }
    e.warmMu.RLock()
    n := len(e.warmPrefix)
    e.warmMu.RUnlock()
    if n > warmPrefixCap {
        t.Fatalf("warm table exceeded cap: %d > %d", n, warmPrefixCap)
    }
}
