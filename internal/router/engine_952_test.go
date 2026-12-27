package router

import (
    "context"
    "testing"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/hardware"
    "github.com/fusion-gateway/fusion-gateway/internal/tokenizer"
)

func Test952_GovernorOffloadHookFires(t *testing.T) {
    cfg := defaultTestSnapshot()
    cfg.Config.Governor.LanGPU.Enabled = true
    cfg.Config.Governor.LanGPU.BackendName = "lan-gpu"
    hw := hardware.NewCollector(&cfg.Config.Hardware)
    e := NewEngine(cfg, hw)
    e.SetLocalReady(true)

    fired := false
    e.SetGovernorOffload(func(req *RouteRequest) *RouteDecision {
        fired = true
        if req.Workload != "planner" {
            t.Errorf("hook got workload %q, want planner", req.Workload)
        }
        return &RouteDecision{Backend: "lan-gpu", Reason: "governor_lan_offload"}
    })

    budget := tokenizer.TokenBudget{InputTokens: 100, TotalBudget: 200}
    ctx := tokenizer.WithTokenBudget(context.Background(), budget)
    ctx = config.WithSnapshot(ctx, cfg)

    dec := e.Decide(ctx, &RouteRequest{Model: "test-model", Workload: "planner"})
    if !fired {
        t.Fatalf("governor offload hook not invoked")
    }
    if dec.Backend != "lan-gpu" || dec.Reason != "governor_lan_offload" {
        t.Fatalf("decision = %s/%s, want lan-gpu/governor_lan_offload", dec.Backend, dec.Reason)
    }
}

func Test952_GovernorOffloadModeLocalWins(t *testing.T) {
    cfg := defaultTestSnapshot()
    cfg.Config.Routing.Mode = "local"
    hw := hardware.NewCollector(&cfg.Config.Hardware)
    e := NewEngine(cfg, hw)
    e.SetLocalReady(false)

    e.SetGovernorOffload(func(req *RouteRequest) *RouteDecision {
        return &RouteDecision{Backend: "lan-gpu", Reason: "governor_lan_offload"}
    })

    budget := tokenizer.TokenBudget{InputTokens: 100, TotalBudget: 200}
    ctx := tokenizer.WithTokenBudget(context.Background(), budget)
    ctx = config.WithSnapshot(ctx, cfg)

    dec := e.Decide(ctx, &RouteRequest{Model: "test-model"})
    if dec.Backend != LocalBackend || dec.Reason != "mode_local" {
        t.Fatalf("mode local must outrank offload hook, got %s/%s", dec.Backend, dec.Reason)
    }
}

func Test952_GovernorOffloadNilNoOp(t *testing.T) {
    cfg := defaultTestSnapshot()
    hw := hardware.NewCollector(&cfg.Config.Hardware)
    e := NewEngine(cfg, hw)
    e.SetLocalReady(true)

    budget := tokenizer.TokenBudget{InputTokens: 100, TotalBudget: 200}
    ctx := tokenizer.WithTokenBudget(context.Background(), budget)
    ctx = config.WithSnapshot(ctx, cfg)

    dec := e.Decide(ctx, &RouteRequest{Model: "test-model"})
    if dec.Backend != LocalBackend {
        t.Fatalf("nil hook must not alter routing, got %s/%s", dec.Backend, dec.Reason)
    }
}

var _ = config.WithSnapshot
