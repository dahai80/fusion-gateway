package router

// #822 router-side: the ForceLocal downgrade pins local even when the
// token budget would divert to cloud, and falls through when the local
// breaker is open.

import (
    "testing"

    "github.com/fusion-gateway/fusion-gateway/internal/hardware"
)

func Test822_ForceLocalPinsLocal(t *testing.T) {
    cfg := rfcSnapshot(t)
    cfg.Config.Routing.TokenThreshold = 10 // would divert to cloud at P3
    hw := hardware.NewCollector(&cfg.Config.Hardware)
    e := NewEngine(cfg, hw)
    e.SetLocalReady(true)

    dec := e.Decide(rfcCtx(cfg, 100, 10), &RouteRequest{Model: "test-model", ForceLocal: "task_budget_hard_fallback_local"})
    if dec.Backend != LocalBackend || dec.Reason != "task_budget_hard_fallback_local" {
        t.Fatalf("ForceLocal must pin local, got %+v", dec)
    }
}

func Test822_ForceLocalFallsThroughOnOpenBreaker(t *testing.T) {
    cfg := rfcSnapshot(t)
    hw := hardware.NewCollector(&cfg.Config.Hardware)
    e := NewEngine(cfg, hw)
    e.SetLocalReady(true)
    e.Trip("local", "test trip")

    dec := e.Decide(rfcCtx(cfg, 100, 10), &RouteRequest{Model: "test-model", ForceLocal: "task_budget_hard_fallback_local"})
    if dec.Backend == LocalBackend && dec.Reason == "task_budget_hard_fallback_local" {
        t.Fatalf("open local breaker must fall through, got %+v", dec)
    }
}
