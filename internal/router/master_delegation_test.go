package router

import (
	"context"
	"fmt"
	"testing"

	"github.com/fusion-gateway/fusion-gateway/internal/config"
	"github.com/fusion-gateway/fusion-gateway/internal/hardware"
)

type masterDelegationSelector struct {
	mockClusterSelector
	delegated bool
}

func (s *masterDelegationSelector) MasterDelegated() bool {
	return s.delegated
}

func (s *masterDelegationSelector) SelectNodeByModel(_, _ string, _ int) (string, error) {
	return "", fmt.Errorf("master delegation must not select a concrete node")
}

func TestDecide_MasterDelegatedSkipsNodeSelection(t *testing.T) {
	cfg := defaultTestSnapshot()
	cfg.Config.Cluster.Enabled = true
	engine := NewEngine(cfg, hardware.NewCollector(&cfg.Config.Hardware))
	engine.Trip("local", "test trip")
	selector := &masterDelegationSelector{
		mockClusterSelector: mockClusterSelector{healthy: 1, nodeID: "node-1"},
		delegated:           true,
	}
	engine.SetClusterSelector(selector)

	decision := engine.Decide(config.WithSnapshot(context.Background(), cfg), &RouteRequest{Model: "cluster-only-model"})
	if decision.Backend != ClusterBackend {
		t.Fatalf("expected cluster backend, got %s: %s", decision.Backend, decision.Reason)
	}
	if decision.NodeID != "" {
		t.Fatalf("expected Master-owned selection, got preselected node %q", decision.NodeID)
	}
}

func TestDecide_MasterDelegationOptOutKeepsModelSelection(t *testing.T) {
	cfg := defaultTestSnapshot()
	cfg.Config.Cluster.Enabled = true
	engine := NewEngine(cfg, hardware.NewCollector(&cfg.Config.Hardware))
	engine.Trip("local", "test trip")
	selector := &masterDelegationSelector{
		mockClusterSelector: mockClusterSelector{healthy: 1, nodeID: "node-1"},
		delegated:           false,
	}
	engine.SetClusterSelector(selector)

	decision := engine.Decide(config.WithSnapshot(context.Background(), cfg), &RouteRequest{Model: "cluster-only-model"})
	if decision.Backend != CloudBackend {
		t.Fatalf("expected local strategy selection failure to fall back to cloud, got %s: %s", decision.Backend, decision.Reason)
	}
}

func TestDecide_MasterDelegationUnavailableFallsToCloud(t *testing.T) {
	cfg := defaultTestSnapshot()
	cfg.Config.Cluster.Enabled = true
	engine := NewEngine(cfg, hardware.NewCollector(&cfg.Config.Hardware))
	engine.Trip("local", "test trip")
	engine.SetClusterSelector(&masterDelegationSelector{
		mockClusterSelector: mockClusterSelector{healthy: 0},
		delegated:           true,
	})

	decision := engine.Decide(config.WithSnapshot(context.Background(), cfg), &RouteRequest{Model: "cluster-only-model"})
	if decision.Backend != CloudBackend {
		t.Fatalf("expected cloud without an available Master, got %s: %s", decision.Backend, decision.Reason)
	}
}

func TestDecide_MasterDelegationBreakerOpenFallsToCloud(t *testing.T) {
	cfg := defaultTestSnapshot()
	cfg.Config.Cluster.Enabled = true
	engine := NewEngine(cfg, hardware.NewCollector(&cfg.Config.Hardware))
	engine.Trip("local", "test trip")
	engine.Trip("cluster", "test trip")
	engine.SetClusterSelector(&masterDelegationSelector{
		mockClusterSelector: mockClusterSelector{healthy: 1},
		delegated:           true,
	})

	decision := engine.Decide(config.WithSnapshot(context.Background(), cfg), &RouteRequest{Model: "cluster-only-model"})
	if decision.Backend != CloudBackend {
		t.Fatalf("expected cluster breaker to block delegation, got %s: %s", decision.Backend, decision.Reason)
	}
}

func TestDecide_MasterDelegationPreservesLocalModelPolicy(t *testing.T) {
	cfg := defaultTestSnapshot()
	cfg.Config.Cluster.Enabled = true
	engine := NewEngine(cfg, hardware.NewCollector(&cfg.Config.Hardware))
	engine.SetLocalReady(true)
	engine.SetLocalModels(func() map[string]bool {
		return map[string]bool{"local-only-model": true}
	})
	engine.SetClusterSelector(&masterDelegationSelector{
		mockClusterSelector: mockClusterSelector{healthy: 1},
		delegated:           true,
	})

	decision := engine.Decide(config.WithSnapshot(context.Background(), cfg), &RouteRequest{Model: "local-only-model"})
	if decision.Backend != LocalBackend {
		t.Fatalf("expected local-exclusive policy before cluster fallback, got %s: %s", decision.Backend, decision.Reason)
	}
}
