package router

// #821: trusted escalation channel tests — consecutive-failure steering to
// cloud is honored only from the trusted plane, only above the configured
// threshold, and only when the allowed set still admits cloud.

import (
    "context"
    "testing"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/hardware"
    "github.com/fusion-gateway/fusion-gateway/internal/middleware"
)

func escalationSnapshot(t *testing.T) *config.ConfigSnapshot {
    t.Helper()
    cfg := rfcSnapshot(t)
    cfg.Config.Routing.Escalation = config.EscalationConfig{Enabled: true, FailureThreshold: 2}
    cfg.Config.Correlation.TrustedTaskKeys = []string{"worker"}
    return cfg
}

func trustedCtx(cfg *config.ConfigSnapshot, name string) context.Context {
    return middleware.ContextWithPrincipal(
        rfcCtx(cfg, 100, 10),
        &middleware.Principal{KeyConfig: &config.AuthKeyConfig{Name: name}})
}

func Test821_TrustedEscalationSteersCloud(t *testing.T) {
    cfg := escalationSnapshot(t)
    hw := hardware.NewCollector(&cfg.Config.Hardware)
    e := NewEngine(cfg, hw)
    e.SetLocalReady(true)

    ctx := trustedCtx(cfg, "worker")
    // #833 fail-closed contract: legit infra failures must declare the
    // "operational" class — unproven provenance is treated as
    // security-classified and refused.
    dec := e.Decide(ctx, &RouteRequest{Model: "glm-cloud/glm-5", EscalationFailures: 2, LastErrorCode: "context_overflow", LastErrorClass: "operational"})
    if dec == nil || dec.Backend != CloudBackend || dec.Reason != "escalation_failure_count" {
        t.Fatalf("trusted caller at threshold must steer cloud, got %+v", dec)
    }
    found := false
    for _, r := range dec.Receipt {
        if r.Candidate == "local" && r.Verdict == "rejected" && r.Reason == "escalation_failure_count" {
            found = true
        }
    }
    if !found {
        t.Fatalf("receipt missing local rejection: %+v", dec.Receipt)
    }
}

func Test821_BelowThresholdFallsThrough(t *testing.T) {
    cfg := escalationSnapshot(t)
    hw := hardware.NewCollector(&cfg.Config.Hardware)
    e := NewEngine(cfg, hw)
    e.SetLocalReady(true)

    ctx := trustedCtx(cfg, "worker")
    dec := e.Decide(ctx, &RouteRequest{Model: "glm-cloud/glm-5", EscalationFailures: 1})
    if dec == nil || dec.Backend != LocalBackend {
        t.Fatalf("below threshold must fall to legacy chain (local), got %+v", dec)
    }
    for _, r := range dec.Receipt {
        if r.Reason == "escalation_failure_count" {
            t.Fatalf("escalation must not fire below threshold: %+v", dec.Receipt)
        }
    }
}

func Test821_UntrustedHeaderIgnored(t *testing.T) {
    cfg := escalationSnapshot(t)
    hw := hardware.NewCollector(&cfg.Config.Hardware)
    e := NewEngine(cfg, hw)
    e.SetLocalReady(true)

    // Anonymous principal (no trusted key): header must never push to cloud.
    ctx := rfcCtx(cfg, 100, 10)
    dec := e.Decide(ctx, &RouteRequest{Model: "glm-cloud/glm-5", EscalationFailures: 10})
    if dec == nil || dec.Backend != LocalBackend {
        t.Fatalf("untrusted escalation header must be ignored, got %+v", dec)
    }
    for _, r := range dec.Receipt {
        if r.Reason == "escalation_failure_count" {
            t.Fatalf("untrusted caller must not produce escalation receipt: %+v", dec.Receipt)
        }
    }
}

func Test821_DisabledOffByDefault(t *testing.T) {
    cfg := escalationSnapshot(t)
    cfg.Config.Routing.Escalation.Enabled = false
    hw := hardware.NewCollector(&cfg.Config.Hardware)
    e := NewEngine(cfg, hw)
    e.SetLocalReady(true)

    ctx := trustedCtx(cfg, "worker")
    dec := e.Decide(ctx, &RouteRequest{Model: "glm-cloud/glm-5", EscalationFailures: 99})
    if dec == nil || dec.Backend != LocalBackend {
        t.Fatalf("disabled channel must not steer, got %+v", dec)
    }
}

// Test821_EscalationRespectsPrivacyGate: escalation outranks the tier hint
// but never the #800 privacy pin — local_only keeps local even from a
// trusted caller at threshold.
func Test821_EscalationRespectsPrivacyGate(t *testing.T) {
    cfg := escalationSnapshot(t)
    cfg.Config.Routing.PrivacyConstraints.Enabled = true
    hw := hardware.NewCollector(&cfg.Config.Hardware)
    e := NewEngine(cfg, hw)
    e.SetLocalReady(true)

    ctx := WithPrivacyPin(trustedCtx(cfg, "worker"), true, false)
    dec := e.Decide(ctx, &RouteRequest{Model: "glm-cloud/glm-5", EscalationFailures: 5, LastErrorClass: "operational"})
    if dec == nil || dec.Backend != LocalBackend {
        t.Fatalf("privacy pin must outrank escalation, got %+v", dec)
    }
    found := false
    for _, r := range dec.Receipt {
        if r.Candidate == "cloud" && r.Verdict == "rejected" && r.Reason == "escalation_cloud_not_allowed" {
            found = true
        }
    }
    if !found {
        t.Fatalf("receipt missing escalation_cloud_not_allowed: %+v", dec.Receipt)
    }
}

// Test821_ThresholdZeroUsesDefault: a threshold left at 0 (or negative)
// after hot-reload falls back to 2 rather than firing on every failure.
func Test821_ThresholdZeroUsesDefault(t *testing.T) {
    cfg := escalationSnapshot(t)
    cfg.Config.Routing.Escalation.FailureThreshold = 0
    hw := hardware.NewCollector(&cfg.Config.Hardware)
    e := NewEngine(cfg, hw)
    e.SetLocalReady(true)

    ctx := trustedCtx(cfg, "worker")
    dec := e.Decide(ctx, &RouteRequest{Model: "glm-cloud/glm-5", EscalationFailures: 1})
    if dec == nil || dec.Backend != LocalBackend {
        t.Fatalf("default threshold 2 must not fire at 1 failure, got %+v", dec)
    }
    dec = e.Decide(ctx, &RouteRequest{Model: "glm-cloud/glm-5", EscalationFailures: 2, LastErrorClass: "operational"})
    if dec == nil || dec.Backend != CloudBackend {
        t.Fatalf("default threshold 2 must fire at 2 failures, got %+v", dec)
    }
}
