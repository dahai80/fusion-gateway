package config

import (
    "os"
    "path/filepath"
    "testing"
)

func Test845RouteTelemetryConfigDefaultsAndLoad(t *testing.T) {
    defaults := DefaultConfig()
    if defaults.Routing.Telemetry.SHMEnabled {
        t.Fatal("shared-memory telemetry must remain opt-in")
    }
    if defaults.Routing.Telemetry.StaleMS != 250 {
        t.Fatalf("default stale window: %d", defaults.Routing.Telemetry.StaleMS)
    }
    path := filepath.Join(t.TempDir(), "config.yaml")
    content := []byte("routing:\n    telemetry:\n        shm_enabled: true\n        stale_ms: 75\n")
    if err := os.WriteFile(path, content, 0o600); err != nil {
        t.Fatal(err)
    }
    snap, err := Load(path)
    if err != nil {
        t.Fatalf("load telemetry config: %v", err)
    }
    if !snap.Config.Routing.Telemetry.SHMEnabled || snap.Config.Routing.Telemetry.StaleMS != 75 {
        t.Fatalf("loaded telemetry config not applied: %+v", snap.Config.Routing.Telemetry)
    }
}

func Test845RouteTelemetryRejectsNegativeStaleWindow(t *testing.T) {
    cfg := DefaultConfig()
    cfg.Routing.Telemetry.StaleMS = -1
    if err := validate(&cfg); err == nil {
        t.Fatal("negative stale window must be rejected")
    }
}
