package server

import (
    "testing"
    "time"
)

// gateway#794: identity proxy bounds are env-tunable with safe fallback —
// valid values win, empty falls back to defaults, invalid values warn and
// fall back (a typo must never brick the portal).
func TestEnvDuration794(t *testing.T) {
    t.Setenv("FUSION_IDENTITY_PROXY_TIMEOUT", "45s")
    if got := envDuration("FUSION_IDENTITY_PROXY_TIMEOUT", 15*time.Second); got != 45*time.Second {
        t.Fatalf("valid env must win, got %s", got)
    }
    t.Setenv("FUSION_IDENTITY_PROXY_TIMEOUT", "not-a-duration")
    if got := envDuration("FUSION_IDENTITY_PROXY_TIMEOUT", 15*time.Second); got != 15*time.Second {
        t.Fatalf("invalid env must fall back, got %s", got)
    }
    t.Setenv("FUSION_IDENTITY_PROXY_TIMEOUT", "-3s")
    if got := envDuration("FUSION_IDENTITY_PROXY_TIMEOUT", 15*time.Second); got != 15*time.Second {
        t.Fatalf("negative env must fall back, got %s", got)
    }
    t.Setenv("FUSION_IDENTITY_PROXY_TIMEOUT", "  ")
    if got := envDuration("FUSION_IDENTITY_PROXY_TIMEOUT", 15*time.Second); got != 15*time.Second {
        t.Fatalf("blank env must fall back, got %s", got)
    }
}

func TestEnvInt794(t *testing.T) {
    t.Setenv("FUSION_IDENTITY_BREAKER_THRESHOLD", "5")
    if got := envInt("FUSION_IDENTITY_BREAKER_THRESHOLD", 3); got != 5 {
        t.Fatalf("valid env must win, got %d", got)
    }
    t.Setenv("FUSION_IDENTITY_BREAKER_THRESHOLD", "abc")
    if got := envInt("FUSION_IDENTITY_BREAKER_THRESHOLD", 3); got != 3 {
        t.Fatalf("invalid env must fall back, got %d", got)
    }
    t.Setenv("FUSION_IDENTITY_BREAKER_THRESHOLD", "0")
    if got := envInt("FUSION_IDENTITY_BREAKER_THRESHOLD", 3); got != 3 {
        t.Fatalf("zero env must fall back, got %d", got)
    }
}

// Package-level resolution: with no env set the defaults match the #602
// constants so existing deployments see zero behavior change.
func TestIdentityBoundsDefaults794(t *testing.T) {
    if identityProxyTimeout != 15*time.Second {
        t.Fatalf("default proxy timeout drifted: %s", identityProxyTimeout)
    }
    if identityBreakerThreshold != 3 {
        t.Fatalf("default breaker threshold drifted: %d", identityBreakerThreshold)
    }
    if identityBreakerCooldown != 30*time.Second {
        t.Fatalf("default breaker cooldown drifted: %s", identityBreakerCooldown)
    }
}
