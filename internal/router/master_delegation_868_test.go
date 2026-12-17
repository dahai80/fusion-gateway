package router

import (
    "context"
    "testing"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/hardware"
)

// countingSelector records whether the engine pre-selected a node. Under
// master chat delegation the master owns node selection (#868) — the gateway
// pre-selecting a concrete node is a second, divergent scheduling decision.
type countingSelector struct {
    mockClusterSelector
    selectByModelCalls int
}

func (c *countingSelector) SelectNodeByModel(strategy, model string, maxConcurrent int) (string, error) {
    c.selectByModelCalls++
    return c.modelNode[model], c.modelErr
}

func masterDelegationSnapshot(ignoreStrategy bool) *config.ConfigSnapshot {
    cfg := defaultTestSnapshot()
    cfg.Config.Cluster.Enabled = true
    cfg.Config.Cluster.Mode = config.ClusterModeMaster
    cfg.Config.Cluster.Master.Address = "http://127.0.0.1:11452"
    cfg.Config.Cluster.Master.IgnoreMasterStrategy = ignoreStrategy
    return cfg
}

// #868: master chat delegation — the engine returns a cluster decision with
// NO pre-selected node; the server layer forwards chat to the master's
// /v1/chat/completions, which performs the authoritative model-aware
// selection. Pre-selecting here would double-schedule and could divert to
// cloud on a stale gateway-side model registry even when the master has a
// healthy node for the model.
func TestDecide_MasterChatDelegation_NoNodePreSelection(t *testing.T) {
    cfg := masterDelegationSnapshot(false)
    hw := hardware.NewCollector(&cfg.Config.Hardware)
    e := NewEngine(cfg, hw)
    e.Trip("local", "test trip")

    sel := &countingSelector{mockClusterSelector: mockClusterSelector{
        healthy:   2,
        modelNode: map[string]string{"served-model": "node-1"},
    }}
    e.SetClusterSelector(sel)

    ctx := config.WithSnapshot(context.Background(), cfg)
    req := &RouteRequest{Model: "served-model", Type: RequestTypeChat}
    dec := e.Decide(ctx, req)
    if dec.Backend != ClusterBackend {
        t.Fatalf("expected cluster backend, got %s (%s)", dec.Backend, dec.Reason)
    }
    if dec.NodeID != "" {
        t.Fatalf("master delegation must not pre-select a node, got %q", dec.NodeID)
    }
    if sel.selectByModelCalls != 0 {
        t.Fatalf("SelectNodeByModel called %d times under delegation, want 0", sel.selectByModelCalls)
    }
}

// ignore_strategy=true keeps gateway-owned selection: the operator explicitly
// opted out of master authority, so the legacy node pre-selection path runs.
func TestDecide_MasterIgnoreStrategy_StillPreSelectsNode(t *testing.T) {
    cfg := masterDelegationSnapshot(true)
    hw := hardware.NewCollector(&cfg.Config.Hardware)
    e := NewEngine(cfg, hw)
    e.Trip("local", "test trip")

    sel := &countingSelector{mockClusterSelector: mockClusterSelector{
        healthy:   2,
        modelNode: map[string]string{"served-model": "node-1"},
    }}
    e.SetClusterSelector(sel)

    ctx := config.WithSnapshot(context.Background(), cfg)
    req := &RouteRequest{Model: "served-model", Type: RequestTypeChat}
    dec := e.Decide(ctx, req)
    if dec.Backend != ClusterBackend {
        t.Fatalf("expected cluster backend, got %s (%s)", dec.Backend, dec.Reason)
    }
    if dec.NodeID != "node-1" {
        t.Fatalf("ignore_strategy must keep node pre-selection, got %q", dec.NodeID)
    }
}
