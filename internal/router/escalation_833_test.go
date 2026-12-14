package router

// Tests for the #833 fail-closed guard-block gate on the #821 escalation
// channel: security-classified (or unproven) failures must never steer
// cloud, even from trusted callers at/above the failure threshold.

import (
    "testing"

    "github.com/fusion-gateway/fusion-gateway/internal/hardware"
)

func Test833_SecurityClassNeverEscalates(t *testing.T) {
    cfg := escalationSnapshot(t)
    hw := hardware.NewCollector(&cfg.Config.Hardware)
    e := NewEngine(cfg, hw)
    e.SetLocalReady(true)

    ctx := trustedCtx(cfg, "worker")
    dec := e.Decide(ctx, &RouteRequest{Model: "glm-cloud/glm-5", EscalationFailures: 5, LastErrorCode: "guard_deny", LastErrorClass: "security"})
    if dec == nil || dec.Backend != LocalBackend {
        t.Fatalf("security class must not escalate, got %+v", dec)
    }
    found := false
    for _, r := range dec.Receipt {
        if r.Candidate == "cloud" && r.Verdict == "rejected" && r.Reason == "escalation_guard_blocked" {
            found = true
        }
    }
    if !found {
        t.Fatalf("receipt missing escalation_guard_blocked: %+v", dec.Receipt)
    }
}

func Test833_GuardCodeBlockedEvenWithoutClass(t *testing.T) {
    cfg := escalationSnapshot(t)
    hw := hardware.NewCollector(&cfg.Config.Hardware)
    e := NewEngine(cfg, hw)
    e.SetLocalReady(true)

    ctx := trustedCtx(cfg, "worker")
    dec := e.Decide(ctx, &RouteRequest{Model: "glm-cloud/glm-5", EscalationFailures: 5, LastErrorCode: "guard_blocked"})
    if dec == nil || dec.Backend != LocalBackend {
        t.Fatalf("guard error code must not escalate, got %+v", dec)
    }
    found := false
    for _, r := range dec.Receipt {
        if r.Reason == "escalation_guard_blocked" {
            found = true
        }
    }
    if !found {
        t.Fatalf("receipt missing escalation_guard_blocked: %+v", dec.Receipt)
    }
}

func Test833_UnprovenProvenanceFailsClosed(t *testing.T) {
    cfg := escalationSnapshot(t)
    hw := hardware.NewCollector(&cfg.Config.Hardware)
    e := NewEngine(cfg, hw)
    e.SetLocalReady(true)

    for _, tc := range []struct {
        name  string
        code  string
        class string
    }{
        {"no class no code", "", ""},
        {"unknown code no class", "mlx_cuda_oob", ""},
        {"unknown class unknown code", "weird", "whatever"},
    } {
        ctx := trustedCtx(cfg, "worker")
        dec := e.Decide(ctx, &RouteRequest{Model: "glm-cloud/glm-5", EscalationFailures: 5, LastErrorCode: tc.code, LastErrorClass: tc.class})
        if dec == nil || dec.Backend != LocalBackend {
            t.Fatalf("%s: fail closed expected, got %+v", tc.name, dec)
        }
        found := false
        for _, r := range dec.Receipt {
            if r.Reason == "escalation_guard_unproven" {
                found = true
            }
        }
        if !found {
            t.Fatalf("%s: receipt missing escalation_guard_unproven: %+v", tc.name, dec.Receipt)
        }
    }
}

func Test833_OperationalClassStillEscalates(t *testing.T) {
    cfg := escalationSnapshot(t)
    hw := hardware.NewCollector(&cfg.Config.Hardware)
    e := NewEngine(cfg, hw)
    e.SetLocalReady(true)

    ctx := trustedCtx(cfg, "worker")
    dec := e.Decide(ctx, &RouteRequest{Model: "glm-cloud/glm-5", EscalationFailures: 3, LastErrorCode: "context_overflow", LastErrorClass: "operational"})
    if dec == nil || dec.Backend != CloudBackend || dec.Reason != "escalation_failure_count" {
        t.Fatalf("operational class must still escalate, got %+v", dec)
    }
}

func Test833_UntrustedSecurityReportStillIgnored(t *testing.T) {
    // Untrusted caller: gate order unchanged — trust gate fires first, no
    // guard receipt either (the header is dropped wholesale).
    cfg := escalationSnapshot(t)
    hw := hardware.NewCollector(&cfg.Config.Hardware)
    e := NewEngine(cfg, hw)
    e.SetLocalReady(true)

    ctx := rfcCtx(cfg, 100, 10)
    dec := e.Decide(ctx, &RouteRequest{Model: "glm-cloud/glm-5", EscalationFailures: 10, LastErrorClass: "security"})
    if dec == nil || dec.Backend != LocalBackend {
        t.Fatalf("untrusted header must be ignored, got %+v", dec)
    }
    for _, r := range dec.Receipt {
        if r.Reason == "escalation_guard_blocked" {
            t.Fatalf("untrusted caller must not produce guard receipt: %+v", dec.Receipt)
        }
    }
}

func Test833_ClassificationTable(t *testing.T) {
    for _, tc := range []struct {
        code, class, wantReason string
    }{
        {"", "security", "escalation_guard_blocked"},
        {"guard_deny", "", "escalation_guard_blocked"},
        {"guard_deny", "operational", "escalation_guard_blocked"},
        {"high_risk_confirm_deny", "", "escalation_guard_blocked"},
        {"context_overflow", "operational", ""},
        {"", "", "escalation_guard_unproven"},
        {"mlx_timeout", "", "escalation_guard_unproven"},
    } {
        _, reason := escalationGuardBlocked(tc.code, tc.class)
        got := reason
        if got == "" {
            got = "<clear>"
        }
        want := tc.wantReason
        if want == "" {
            want = "<clear>"
        }
        if got != want {
            t.Fatalf("escalationGuardBlocked(%q,%q) = %q, want %q", tc.code, tc.class, got, want)
        }
    }
}
