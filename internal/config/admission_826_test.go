package config

// #826: routing.admission_v2 + routing.prefix_affinity validation.

import "testing"

func Test826_AdmissionV2Validation(t *testing.T) {
    cfg := DefaultConfig()
    cfg.Routing.AdmissionV2.Enabled = true
    cfg.Routing.AdmissionV2.SafetyMarginBytes = 0
    if err := validate(&cfg); err == nil {
        t.Fatalf("zero safety_margin_bytes must fail when enabled")
    }

    cfg = DefaultConfig()
    cfg.Routing.AdmissionV2.Enabled = true
    cfg.Routing.AdmissionV2.KvGeometry["m"] = KvGeometryConfig{KvLayers: 0, KvHeads: 8, HeadDim: 128, DtypeBytes: 2}
    if err := validate(&cfg); err == nil {
        t.Fatalf("zero kv_geometry field must fail")
    }

    cfg = DefaultConfig()
    if err := validate(&cfg); err != nil {
        t.Fatalf("disabled admission_v2 defaults must validate: %v", err)
    }
}

func Test826_PrefixAffinityValidation(t *testing.T) {
    cfg := DefaultConfig()
    cfg.Routing.PrefixAffinity.Enabled = true
    cfg.Routing.PrefixAffinity.MinHits = 1
    if err := validate(&cfg); err == nil {
        t.Fatalf("min_hits < 2 must fail")
    }

    cfg = DefaultConfig()
    cfg.Routing.PrefixAffinity.Enabled = true
    cfg.Routing.PrefixAffinity.TTLSeconds = 0
    if err := validate(&cfg); err == nil {
        t.Fatalf("zero ttl must fail when enabled")
    }

    cfg = DefaultConfig()
    if err := validate(&cfg); err != nil {
        t.Fatalf("disabled prefix_affinity defaults must validate: %v", err)
    }
}
