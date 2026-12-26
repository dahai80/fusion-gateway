package main

import (
	"testing"

	"github.com/fusion-gateway/fusion-gateway/internal/config"
)

func TestInsightsSLOConfigBoundaryPreservesExplicitValues(t *testing.T) {
	streaming := true
	attainment := 95.0
	converted := insightsSLOConfig(config.SLOConfig{
		TTFT: &config.SLOThreshold{TargetMS: 500, AttainmentPct: &attainment, Streaming: &streaming},
		TPOT: &config.SLOThreshold{TargetMS: 20, AttainmentPct: &attainment, Streaming: &streaming},
	})
	if converted.TTFT == nil || converted.TTFT.TargetMS != 500 || converted.TTFT.AttainmentPct != &attainment || converted.TTFT.Streaming != &streaming {
		t.Fatalf("TTFT configuration changed at boundary: %#v", converted.TTFT)
	}
	if converted.TPOT == nil || converted.TPOT.TargetMS != 20 {
		t.Fatalf("TPOT configuration changed at boundary: %#v", converted.TPOT)
	}
	if converted.EndToEnd != nil {
		t.Fatalf("disabled end-to-end threshold became enabled: %#v", converted.EndToEnd)
	}
}

func TestInsightsSLOConfigBoundaryReplacesWithEmpty(t *testing.T) {
	converted := insightsSLOConfig(config.SLOConfig{})
	if converted.TTFT != nil || converted.TPOT != nil || converted.EndToEnd != nil {
		t.Fatalf("empty configuration retained thresholds: %#v", converted)
	}
}
