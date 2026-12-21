package config

import "testing"

// #868: cluster.enabled with no explicit mode defaults to master — the
// fusion-multi-node master is the single source of node membership and
// strategy, and standalone node lists drift from it. ignore_strategy stays
// default-false (honor the master).
func TestClusterEnabledDefaultsModeToMaster(t *testing.T) {
    cfg := DefaultConfig()
    cfg.Cluster.Enabled = true
    cfg.Cluster.Master.Address = "http://127.0.0.1:11452"

    if err := validate(&cfg); err != nil {
        t.Fatalf("validate failed: %v", err)
    }
    if cfg.Cluster.Mode != ClusterModeMaster {
        t.Fatalf("cluster.mode = %q, want %q (default when enabled and omitted)", cfg.Cluster.Mode, ClusterModeMaster)
    }
}

// The default must not force master onto deployments that explicitly chose
// standalone, and must not leak into disabled cluster sections.
func TestClusterModeDefaultRespectsExplicitStandalone(t *testing.T) {
    cfg := DefaultConfig()
    cfg.Cluster.Enabled = true
    cfg.Cluster.Mode = ClusterModeStandalone

    if err := validate(&cfg); err != nil {
        t.Fatalf("validate failed: %v", err)
    }
    if cfg.Cluster.Mode != ClusterModeStandalone {
        t.Fatalf("explicit standalone was overwritten to %q", cfg.Cluster.Mode)
    }
}

// A defaulted master mode with no master address is a loud misconfig, not a
// silent empty node set — the existing #118/#119 gate must still fire.
func TestClusterDefaultedMasterRequiresMasterAddress(t *testing.T) {
    cfg := DefaultConfig()
    cfg.Cluster.Enabled = true

    err := validate(&cfg)
    if err == nil {
        t.Fatal("cluster.enabled defaulting to master with no master.address must fail validation")
    }
}
