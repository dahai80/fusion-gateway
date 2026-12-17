package config

import (
    "os"
    "path/filepath"
    "testing"
    "time"
)

func TestHarnessConfigValidationAndDefaults(t *testing.T) {
    t.Setenv("FUSION_HOME", "/tmp/fusion-home")
    cfg := &Config{}
    if err := ValidateHarness(cfg); err != nil {
        t.Fatalf("disabled config must be inert: %v", err)
    }
    cfg.Routing.Harness.Enabled = true
    if err := ValidateHarness(cfg); err != nil {
        t.Fatalf("enabled harness must default its UDS path: %v", err)
    }
    if cfg.Routing.Harness.SocketPath != "/tmp/fusion-home/run/harness.sock" {
        t.Fatalf("unexpected UDS default: %s", cfg.Routing.Harness.SocketPath)
    }
    cfg.Routing.Harness.Timeout = time.Second
    if err := ValidateHarness(cfg); err != nil {
        t.Fatal(err)
    }
    if cfg.Routing.Harness.Timeout != 50*time.Millisecond {
        t.Fatalf("timeout must be capped at 50ms: %s", cfg.Routing.Harness.Timeout)
    }
    if cfg.Routing.Harness.MaxQueue != 1024 || cfg.Routing.Harness.MaxRecords != 4096 || cfg.Routing.Harness.MaxBytes != 64<<20 {
        t.Fatalf("WAL bounds not defaulted: %#v", cfg.Routing.Harness)
    }
    home, err := os.UserHomeDir()
    if err != nil {
        t.Fatal(err)
    }
    if cfg.Routing.Harness.WALDir != filepath.Join(home, ".fusion-gateway", "harness-wal") {
        t.Fatalf("WAL directory must be expanded: %s", cfg.Routing.Harness.WALDir)
    }
}

func TestHarnessConfigFusionHomeFallback(t *testing.T) {
    t.Setenv("FUSION_HOME", "")
    home, err := os.UserHomeDir()
    if err != nil {
        t.Fatal(err)
    }
    cfg := &Config{}
    cfg.Routing.Harness.Enabled = true
    if err := ValidateHarness(cfg); err != nil {
        t.Fatal(err)
    }
    want := filepath.Join(home, ".fusion", "run", "harness.sock")
    if cfg.Routing.Harness.SocketPath != want {
        t.Fatalf("unexpected fallback UDS path: got %s want %s", cfg.Routing.Harness.SocketPath, want)
    }
}
