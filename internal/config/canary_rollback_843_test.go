package config

import (
    "math"
    "testing"
)

func Test843_CanaryRollbackValidation(t *testing.T) {
    cfg := &Config{}
    if err := ValidateCanaryRollback(cfg); err != nil {
        t.Fatalf("disabled rollback rejected: %v", err)
    }
    cfg.Routing.CanaryRollback = CanaryRollbackConfig{Enabled: true, Roles: []string{" Coder "}}
    if err := ValidateCanaryRollback(cfg); err != nil {
        t.Fatalf("valid enabled rollback rejected: %v", err)
    }
    got := cfg.Routing.CanaryRollback
    if got.ErrorRateThreshold != 0.10 || got.TimeoutRateThreshold != 0.05 || got.WindowSeconds != 60 || got.CooldownSeconds != 300 || got.WarmupSeconds != 30 || got.MinimumSamples != 20 || got.StableMinimumSamples != 20 {
        t.Fatalf("enabled defaults not repaired: %+v", got)
    }
    if len(got.Roles) != 1 || got.Roles[0] != "coder" {
        t.Fatalf("roles not normalized: %+v", got.Roles)
    }
}

func Test843_CanaryRollbackValidationRejectsUnsafeValues(t *testing.T) {
    tests := []struct {
        name string
        mutate func(*CanaryRollbackConfig)
    }{
        {name: "missing roles", mutate: func(cfg *CanaryRollbackConfig) { cfg.Roles = nil }},
        {name: "invalid role", mutate: func(cfg *CanaryRollbackConfig) { cfg.Roles = []string{"tenant/secret"} }},
        {name: "negative error threshold", mutate: func(cfg *CanaryRollbackConfig) { cfg.ErrorRateThreshold = -0.1 }},
        {name: "excessive timeout threshold", mutate: func(cfg *CanaryRollbackConfig) { cfg.TimeoutRateThreshold = 1.1 }},
        {name: "nan error threshold", mutate: func(cfg *CanaryRollbackConfig) { cfg.ErrorRateThreshold = math.NaN() }},
        {name: "infinite timeout threshold", mutate: func(cfg *CanaryRollbackConfig) { cfg.TimeoutRateThreshold = math.Inf(1) }},
        {name: "negative window", mutate: func(cfg *CanaryRollbackConfig) { cfg.WindowSeconds = -1 }},
        {name: "negative cooldown", mutate: func(cfg *CanaryRollbackConfig) { cfg.CooldownSeconds = -1 }},
        {name: "negative warmup", mutate: func(cfg *CanaryRollbackConfig) { cfg.WarmupSeconds = -1 }},
        {name: "negative canary samples", mutate: func(cfg *CanaryRollbackConfig) { cfg.MinimumSamples = -1 }},
        {name: "negative stable samples", mutate: func(cfg *CanaryRollbackConfig) { cfg.StableMinimumSamples = -1 }},
    }
    for _, tc := range tests {
        t.Run(tc.name, func(t *testing.T) {
            cfg := &Config{Routing: RoutingConfig{CanaryRollback: CanaryRollbackConfig{
                Enabled: true,
                ErrorRateThreshold: 0.10,
                TimeoutRateThreshold: 0.05,
                WindowSeconds: 60,
                CooldownSeconds: 300,
                WarmupSeconds: 30,
                MinimumSamples: 20,
                StableMinimumSamples: 20,
                Roles: []string{"coder"},
            }}}
            tc.mutate(&cfg.Routing.CanaryRollback)
            if err := ValidateCanaryRollback(cfg); err == nil {
                t.Fatalf("unsafe enabled config accepted: %+v", cfg.Routing.CanaryRollback)
            }
        })
    }
}
