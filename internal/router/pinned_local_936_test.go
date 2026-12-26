package router

// #936: a policy-pinned local request (cloud_models allowlist miss, explicit
// ForceLocal downgrade) must fail closed when the local breaker is down —
// never divert to a cloud provider. The old behavior silently served a
// pinned-local model by cloud glm-5 (fusion-eval fc-local arm measured the
// wrong system, and cloud streams carry no usage frame).

import (
    "net/http"
    "testing"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/hardware"
)

func new936Engine(t *testing.T, cloudModels []string) (*Engine, *config.ConfigSnapshot) {
    t.Helper()
    cfg := defaultTestSnapshot()
    cfg.Config.Routing.CloudModels = cloudModels
    // Mirror the production shape (#936): the model IS in the local set and
    // IS cloud-mapped, so localExclusiveDecision is nil — only the
    // cloud_models allowlist pins it local.
    cfg.Config.Routing.Fallback.Enabled = true
    cfg.Config.Routing.Fallback.ModelMapping = map[string]string{
        "qwen3.5-4b-4bit-mtp": "glm5.2",
        "test-model":          "glm5.2",
    }
    cfg.Config.Routing.CircuitBreaker.Timeout = 50 * time.Millisecond
    hw := hardware.NewCollector(&cfg.Config.Hardware)
    e := NewEngine(cfg, hw)
    e.SetLocalReady(true)
    e.SetLocalModels(func() map[string]bool {
        return map[string]bool{"qwen3.5-4b-4bit-mtp": true}
    })
    return e, cfg
}

// P0 breaker-open branch: allowlist-pinned model + open local breaker must
// reject (fail closed), not fall through to cluster/cloud.
func Test936_AllowlistPinnedBreakerOpenFailsClosed(t *testing.T) {
    e, cfg := new936Engine(t, []string{"glm*"})
    e.Trip("local", "forced_test_trip")

    dec := e.Decide(probeCtx(cfg, 10, 90), &RouteRequest{Model: "qwen3.5-4b-4bit-mtp"})
    if !dec.Rejected {
        t.Fatalf("pinned-local request with open breaker must reject, got backend %s reason %s", dec.Backend, dec.Reason)
    }
    if dec.Backend == CloudBackend {
        t.Fatalf("pinned-local request must never divert to cloud, reason %s", dec.Reason)
    }
    if dec.RejectStatus != http.StatusTooManyRequests {
        t.Errorf("expected 429 RejectStatus, got %d", dec.RejectStatus)
    }
    if dec.RejectRetryAfter <= 0 {
        t.Errorf("expected positive RejectRetryAfter, got %d", dec.RejectRetryAfter)
    }
    if dec.Reason != "local_pinned_breaker_open" {
        t.Errorf("reason = %q, want local_pinned_breaker_open", dec.Reason)
    }
}

// #535 half-open admission gate: while the recovery probe is in flight, a
// pinned-local request must reject, not divert to cloud.
func Test936_AllowlistPinnedHalfOpenProbeBusyFailsClosed(t *testing.T) {
    e, cfg := new936Engine(t, []string{"glm*"})

    e.Trip("local", "forced_test_trip")
    time.Sleep(80 * time.Millisecond) // open -> half_open on next read

    first := e.Decide(probeCtx(cfg, 10, 90), &RouteRequest{Model: "qwen3.5-4b-4bit-mtp"})
    if first.Backend != LocalBackend {
        t.Fatalf("first half-open request must carry the probe, got %s: %s", first.Backend, first.Reason)
    }

    second := e.Decide(probeCtx(cfg, 10, 90), &RouteRequest{Model: "qwen3.5-4b-4bit-mtp"})
    if !second.Rejected {
        t.Fatalf("pinned-local request must reject while probe in flight, got backend %s reason %s", second.Backend, second.Reason)
    }
    if second.Backend == CloudBackend {
        t.Fatalf("pinned-local request must never divert to cloud while probe in flight, reason %s", second.Reason)
    }
    if second.Reason != "local_pinned_breaker_open" {
        t.Errorf("reason = %q, want local_pinned_breaker_open", second.Reason)
    }
}

// Explicit ForceLocal downgrade (#822) with an open local breaker must fail
// closed too — the fall-through must never reach cloud.
func Test936_ForceLocalBreakerOpenFailsClosed(t *testing.T) {
    e, cfg := new936Engine(t, nil)
    e.Trip("local", "forced_test_trip")

    dec := e.Decide(probeCtx(cfg, 10, 90), &RouteRequest{Model: "test-model", ForceLocal: "task_budget_hard_fallback_local"})
    if !dec.Rejected {
        t.Fatalf("ForceLocal request with open breaker must reject, got backend %s reason %s", dec.Backend, dec.Reason)
    }
    if dec.Backend == CloudBackend {
        t.Fatalf("ForceLocal request must never divert to cloud, reason %s", dec.Reason)
    }
    if dec.Reason != "local_pinned_breaker_open" {
        t.Errorf("reason = %q, want local_pinned_breaker_open", dec.Reason)
    }
}
