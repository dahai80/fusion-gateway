package main

import (
    "testing"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
)

// #765: pricing.overrides win over model_pricing on key collision; distinct
// keys merge into one longest-prefix table.
func Test765_MergedPricingTable(t *testing.T) {
    p := config.PricingConfig{
        ModelPricing: map[string]config.ModelPrice{
            "glm-5": {InputPerMTok: 1.0, OutputPerMTok: 2.0},
            "qwen":  {InputPerMTok: 0.5},
        },
        Overrides: map[string]config.ModelPrice{
            "glm-5": {InputPerMTok: 0.8, OutputPerMTok: 1.6},
            "cc-*":  {InputPerMTok: 3.0},
        },
    }
    m := mergedPricingTable(p)
    if m["glm-5"].InputPerMTok != 0.8 {
        t.Fatalf("override must replace base rate, got %v", m["glm-5"])
    }
    if m["qwen"].InputPerMTok != 0.5 || m["cc-*"].InputPerMTok != 3.0 {
        t.Fatalf("merge must keep base + add override keys: %v", m)
    }
    if got := mergedPricingTable(config.PricingConfig{ModelPricing: p.ModelPricing}); len(got) != 2 {
        t.Fatalf("no overrides = base table unchanged, got %v", got)
    }
}
