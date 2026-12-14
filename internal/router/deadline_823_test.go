package router

// #823: deadline-aware divert tests — forecast over deadline diverts,
// on_miss modes, stay-local pin suppressed, privacy pin absolute,
// missing/zero header = no-op.

import (
    "testing"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/hardware"
)

func deadlineSnapshot(t *testing.T, onMiss string) *config.ConfigSnapshot {
    t.Helper()
    cfg := rfcSnapshot(t)
    cfg.Config.Routing.Deadline = config.DeadlineConfig{Enabled: true, OnMiss: onMiss}
    return cfg
}

func Test823_ForecastOverDeadlineDiverts(t *testing.T) {
    cfg := deadlineSnapshot(t, "serve_local")
    hw := hardware.NewCollector(&cfg.Config.Hardware)
    e := NewEngine(cfg, hw)
    e.SetLocalReady(true)
    // 10 waiting x 0.5s p95 = 5000ms forecast; caller budget 2000ms.
    hw.SetLatestForTest(hardware.HardwareMetrics{MLXRequestsWaiting: 10, MLXTTFTP95Seconds: 0.5})

    dec := e.Decide(rfcCtx(cfg, 100, 10), &RouteRequest{Model: "glm-cloud/glm-5", DeadlineMS: 2000})
    if dec == nil || dec.Backend != CloudBackend || dec.Reason != "deadline_budget_exceeded" {
        t.Fatalf("forecast over deadline must divert, got %+v", dec)
    }
    found := false
    for _, r := range dec.Receipt {
        if r.Candidate == "local" && r.Verdict == "rejected" && r.Reason == "deadline_budget_exceeded" {
            found = true
        }
    }
    if !found {
        t.Fatalf("receipt missing deadline local rejection: %+v", dec.Receipt)
    }
}

func Test823_ForecastWithinDeadlineNoOp(t *testing.T) {
    cfg := deadlineSnapshot(t, "serve_local")
    hw := hardware.NewCollector(&cfg.Config.Hardware)
    e := NewEngine(cfg, hw)
    e.SetLocalReady(true)
    hw.SetLatestForTest(hardware.HardwareMetrics{MLXRequestsWaiting: 2, MLXTTFTP95Seconds: 0.5})

    dec := e.Decide(rfcCtx(cfg, 100, 10), &RouteRequest{Model: "test-model", DeadlineMS: 5000})
    if dec == nil || dec.Backend != LocalBackend {
        t.Fatalf("forecast within deadline must stay local, got %+v", dec)
    }
}

func Test823_MissingHeaderNoOp(t *testing.T) {
    cfg := deadlineSnapshot(t, "reject_504")
    hw := hardware.NewCollector(&cfg.Config.Hardware)
    e := NewEngine(cfg, hw)
    e.SetLocalReady(true)
    hw.SetLatestForTest(hardware.HardwareMetrics{MLXRequestsWaiting: 2, MLXTTFTP95Seconds: 0.5})

    dec := e.Decide(rfcCtx(cfg, 100, 10), &RouteRequest{Model: "test-model"})
    if dec == nil || dec.Backend != LocalBackend {
        t.Fatalf("no deadline header must be a no-op, got %+v", dec)
    }
}

func Test823_OnMissReject504(t *testing.T) {
    cfg := deadlineSnapshot(t, "reject_504")
    cfg.Config.Routing.PrivacyConstraints.Enabled = true // cloud excluded
    hw := hardware.NewCollector(&cfg.Config.Hardware)
    e := NewEngine(cfg, hw)
    e.SetLocalReady(true)
    hw.SetLatestForTest(hardware.HardwareMetrics{MLXRequestsWaiting: 10, MLXTTFTP95Seconds: 0.5})

    ctx := WithPrivacyPin(rfcCtx(cfg, 100, 10), true, false)
    dec := e.Decide(ctx, &RouteRequest{Model: "test-model", DeadlineMS: 1000})
    if dec == nil || !dec.Rejected || dec.Reason != "deadline_unreachable" || dec.RejectStatus != 504 {
        t.Fatalf("reject_504 on_miss must reject, got %+v", dec)
    }
}

// Test823_OnMissServeLocalSkipsWarmPin: serve_local falls through to the
// chain and the warm-prefix stay-local pin is suppressed for deadline
// requests (latency outranks cache warmth).
func Test823_OnMissServeLocalSkipsWarmPin(t *testing.T) {
    cfg := deadlineSnapshot(t, "serve_local")
    cfg.Config.Routing.PrivacyConstraints.Enabled = true // cloud excluded → miss
    hw := hardware.NewCollector(&cfg.Config.Hardware)
    e := NewEngine(cfg, hw)
    e.SetLocalReady(true)
    e.RecordWarmPrefix("space-dl", "test-model", 9000)
    hw.SetLatestForTest(hardware.HardwareMetrics{MLXRequestsWaiting: 10, MLXTTFTP95Seconds: 0.5})

    ctx := WithPrivacyPin(rfcCtx(cfg, 100, 10), true, false)
    dec := e.Decide(ctx, &RouteRequest{Model: "test-model", SpaceID: "space-dl", DeadlineMS: 1000})
    if dec == nil || dec.Backend != LocalBackend {
        t.Fatalf("serve_local miss must serve local, got %+v", dec)
    }
    if dec.Reason == "warm_prefix_affinity" {
        t.Fatalf("deadline requests must skip the warm pin, got %+v", dec)
    }

    // Control: same session without a deadline still pins via warmth.
    hw.SetLatestForTest(hardware.HardwareMetrics{})
    dec = e.Decide(WithPrivacyPin(rfcCtx(cfg, 100, 10), true, false), &RouteRequest{Model: "test-model", SpaceID: "space-dl"})
    if dec == nil || dec.Reason != "warm_prefix_affinity" {
        t.Fatalf("control without deadline must warm-pin, got %+v", dec)
    }
}

// Test823_PrivacyPinStillAbsolute: even with a deadline and usable cloud,
// a local_only pin keeps the request local (the allowed set wins first).
func Test823_PrivacyPinStillAbsolute(t *testing.T) {
    cfg := deadlineSnapshot(t, "serve_local")
    cfg.Config.Routing.PrivacyConstraints.Enabled = true
    hw := hardware.NewCollector(&cfg.Config.Hardware)
    e := NewEngine(cfg, hw)
    e.SetLocalReady(true)
    hw.SetLatestForTest(hardware.HardwareMetrics{MLXRequestsWaiting: 10, MLXTTFTP95Seconds: 0.5})

    ctx := WithPrivacyPin(rfcCtx(cfg, 100, 10), true, false)
    dec := e.Decide(ctx, &RouteRequest{Model: "glm-cloud/glm-5", DeadlineMS: 100})
    if dec == nil || dec.Backend == CloudBackend {
        t.Fatalf("privacy pin must outrank deadline divert, got %+v", dec)
    }
}

// Test823_DisabledOffByDefault: routing.deadline disabled ignores the header.
func Test823_DisabledOffByDefault(t *testing.T) {
    cfg := rfcSnapshot(t)
    hw := hardware.NewCollector(&cfg.Config.Hardware)
    e := NewEngine(cfg, hw)
    e.SetLocalReady(true)

    dec := e.Decide(rfcCtx(cfg, 100, 10), &RouteRequest{Model: "test-model", DeadlineMS: 1})
    if dec == nil || dec.Backend != LocalBackend {
        t.Fatalf("disabled deadline must be a no-op, got %+v", dec)
    }
}
