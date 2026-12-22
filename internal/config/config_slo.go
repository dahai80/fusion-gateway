package config

import (
	"fmt"
	"math"
)

func validateInsightsSLO(cfg SLOConfig) error {
	thresholds := []struct {
		name  string
		value *SLOThreshold
	}{{"ttft", cfg.TTFT}, {"tpot", cfg.TPOT}, {"end_to_end", cfg.EndToEnd}}
	var stream *bool
	for _, entry := range thresholds {
		threshold := entry.value
		if threshold == nil {
			continue
		}
		if math.IsNaN(threshold.TargetMS) || math.IsInf(threshold.TargetMS, 0) || threshold.TargetMS <= 0 {
			return fmt.Errorf("insights.slo.%s.target_ms must be positive and finite", entry.name)
		}
		if threshold.AttainmentPct == nil || *threshold.AttainmentPct < 0 || *threshold.AttainmentPct > 100 || math.IsNaN(*threshold.AttainmentPct) {
			return fmt.Errorf("insights.slo.%s.attainment_pct must be within [0, 100]", entry.name)
		}
		if threshold.Streaming != nil {
			if stream != nil && *stream != *threshold.Streaming {
				return fmt.Errorf("insights.slo thresholds must use one consistent streaming population")
			}
			value := *threshold.Streaming
			stream = &value
		} else if stream != nil {
			return fmt.Errorf("insights.slo.%s.streaming must be explicit on every enabled threshold", entry.name)
		} else {
			for _, other := range thresholds {
				if other.value != nil && other.value.Streaming != nil {
					return fmt.Errorf("insights.slo.%s.streaming must be explicit on every enabled threshold", entry.name)
				}
			}
		}
	}
	return nil
}
