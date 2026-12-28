package config

// #952: governor (MemoryGovernor) config validation.

import "testing"

func Test952_GovernorValidation(t *testing.T) {
    cfg := DefaultConfig()
    cfg.Governor.Enabled = true
    cfg.Governor.MemoryRatioL1 = 0.82
    cfg.Governor.MemoryRatioL2 = 0.72
    if err := validate(&cfg); err == nil {
        t.Fatalf("l1 >= l2 threshold ordering must fail")
    }

    cfg = DefaultConfig()
    cfg.Governor.Enabled = true
    cfg.Governor.MemoryRatioL1 = 0.72
    cfg.Governor.MemoryRatioL2 = 0.82
    cfg.Governor.MemoryRatioL3 = 0.80
    if err := validate(&cfg); err == nil {
        t.Fatalf("l3 <= l2 threshold ordering must fail")
    }

    cfg = DefaultConfig()
    cfg.Governor.Enabled = true
    cfg.Governor.SampleIntervalMS = 0
    if err := validate(&cfg); err == nil {
        t.Fatalf("zero sample_interval_ms must fail")
    }

    cfg = DefaultConfig()
    cfg.Governor.Enabled = true
    cfg.Governor.SampleIntervalMS = 500
    if err := validate(&cfg); err != nil {
        t.Fatalf("valid governor defaults must pass: %v", err)
    }

    cfg = DefaultConfig()
    if err := validate(&cfg); err != nil {
        t.Fatalf("disabled governor defaults must validate: %v", err)
    }
    if cfg.Governor.Enabled {
        t.Fatalf("governor must default to disabled")
    }
    if cfg.Governor.SampleIntervalMS != 500 {
        t.Fatalf("default sample_interval_ms must be 500, got %d", cfg.Governor.SampleIntervalMS)
    }
}
