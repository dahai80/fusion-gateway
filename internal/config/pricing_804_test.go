package config

import (
    "strings"
    "testing"
)

// Test804_BackendRatesValidation: backend_rates rates (including the
// #804 cached-input rate) must be non-negative; a valid cached rate
// passes validate().
func Test804_BackendRatesValidation(t *testing.T) {
    cfg := DefaultConfig()
    cfg.Pricing.BackendRates = map[string]BackendPrice{
        "cloud": {InputPerMTok: 1.0, CachedInputPerMTok: -0.1, OutputPerMTok: 2.0},
    }
    err := validate(&cfg)
    if err == nil || !strings.Contains(err.Error(), "backend_rates[cloud]") || !strings.Contains(err.Error(), "cached_input") {
        t.Fatalf("negative cached-input rate must be rejected, got: %v", err)
    }

    cfg.Pricing.BackendRates = map[string]BackendPrice{
        "cloud":  {InputPerMTok: 1.0, CachedInputPerMTok: 0.1, OutputPerMTok: 2.0},
        "local":  {GPURatePerSec: 0.0004},
    }
    if err := validate(&cfg); err != nil {
        t.Fatalf("valid backend_rates must pass: %v", err)
    }
}

// Test805_RFCStagesValidation: the stay-local band must sit below the
// escalation knee when the stages are enabled; non-negative thresholds.
func Test805_RFCStagesValidation(t *testing.T) {
    cfg := DefaultConfig()
    cfg.Routing.RFCStages.Enabled = true
    cfg.Routing.RFCStages.StayLocalBandMinTokens = 65536
    cfg.Routing.RFCStages.EscalationContextTokens = 32768
    err := validate(&cfg)
    if err == nil || !strings.Contains(err.Error(), "stay_local_band_min_tokens") {
        t.Fatalf("band above escalation knee must be rejected, got: %v", err)
    }

    cfg.Routing.RFCStages.StayLocalBandMinTokens = 32768
    cfg.Routing.RFCStages.EscalationContextTokens = 65536
    if err := validate(&cfg); err != nil {
        t.Fatalf("sane rfc_stages must pass: %v", err)
    }
}
