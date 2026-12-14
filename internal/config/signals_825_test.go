package config

// #825: routing.signals + routing.hysteresis validation.

import "testing"

func Test825_SignalsValidation(t *testing.T) {
    cfg := DefaultConfig()
    cfg.Routing.Signals.Enabled = true
    cfg.Routing.Signals.PrefixHitRatio = 1.5
    if err := validate(&cfg); err == nil {
        t.Fatalf("prefix_hit_ratio out of range must fail")
    }

    cfg = DefaultConfig()
    cfg.Routing.Signals.Enabled = true
    cfg.Routing.Signals.QueuedPromptTokens = 0
    if err := validate(&cfg); err == nil {
        t.Fatalf("zero queued_prompt_tokens must fail when enabled")
    }

    cfg = DefaultConfig()
    if err := validate(&cfg); err != nil {
        t.Fatalf("disabled signals defaults must validate: %v", err)
    }
}

func Test825_HysteresisValidation(t *testing.T) {
    cfg := DefaultConfig()
    cfg.Routing.Hysteresis.Enabled = true
    cfg.Routing.Hysteresis.SystemMemoryExitRatio = 0.95 // >= enter 0.9
    if err := validate(&cfg); err == nil {
        t.Fatalf("exit >= enter must fail")
    }

    cfg = DefaultConfig()
    cfg.Routing.Hysteresis.Enabled = true
    cfg.Routing.Hysteresis.MLXMemoryExitRatio = 0.8 // >= enter 0.7
    if err := validate(&cfg); err == nil {
        t.Fatalf("mlx exit >= enter must fail")
    }

    cfg = DefaultConfig()
    if err := validate(&cfg); err != nil {
        t.Fatalf("disabled hysteresis defaults must validate: %v", err)
    }
}
