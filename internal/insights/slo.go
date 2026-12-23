package insights

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"time"
)

var ErrInvalidSLOConfig = errors.New("invalid insights SLO configuration")

type SLOConfig struct {
	TTFT     *SLOThreshold `mapstructure:"ttft" json:"ttft,omitempty"`
	TPOT     *SLOThreshold `mapstructure:"tpot" json:"tpot,omitempty"`
	EndToEnd *SLOThreshold `mapstructure:"end_to_end" json:"end_to_end,omitempty"`
}

type SLOThreshold struct {
	TargetMS      float64  `mapstructure:"target_ms" json:"target_ms"`
	AttainmentPct *float64 `mapstructure:"attainment_pct" json:"attainment_pct"`
	Streaming     *bool    `mapstructure:"streaming" json:"streaming,omitempty"`
}

type SLOMetricAttainment struct {
	TargetMS              float64    `json:"target_ms"`
	TargetAttainmentPct   float64    `json:"target_attainment_pct"`
	ObservedAttainmentPct *float64   `json:"observed_attainment_pct,omitempty"`
	AttainingSamples      int64      `json:"attaining_samples"`
	Status                string     `json:"status"`
	Metric                MetricMeta `json:"metric"`
}

type SLOAttainment struct {
	Status              string                         `json:"status"`
	JointAttainmentPct  *float64                       `json:"joint_attainment_pct,omitempty"`
	AttainingRequests   int64                          `json:"attaining_requests"`
	EligibleRequests    int64                          `json:"eligible_requests"`
	Population          Population                     `json:"population"`
	TargetAttainmentPct *float64                       `json:"target_attainment_pct,omitempty"`
	Metrics             map[string]SLOMetricAttainment `json:"metrics"`
}

type SLOResponse struct {
	Attainment SLOAttainment `json:"attainment"`
	Meta       ResponseMeta  `json:"meta"`
}

func (s *Service) SetSLOConfig(cfg SLOConfig) {
	s.sloConfig.Store(cloneSLOConfig(cfg))
}

func cloneSLOConfig(cfg SLOConfig) *SLOConfig {
	copy := cfg
	copy.TTFT = cloneSLOThreshold(cfg.TTFT)
	copy.TPOT = cloneSLOThreshold(cfg.TPOT)
	copy.EndToEnd = cloneSLOThreshold(cfg.EndToEnd)
	return &copy
}

func cloneSLOThreshold(value *SLOThreshold) *SLOThreshold {
	if value == nil {
		return nil
	}
	copy := *value
	if value.AttainmentPct != nil {
		attainment := *value.AttainmentPct
		copy.AttainmentPct = &attainment
	}
	if value.Streaming != nil {
		streaming := *value.Streaming
		copy.Streaming = &streaming
	}
	return &copy
}

type sloMetricDefinition struct {
	name      string
	column    string
	threshold *SLOThreshold
}

func sloThresholds(cfg SLOConfig) []sloMetricDefinition {
	return []sloMetricDefinition{{"ttft", "ttft_ms", cfg.TTFT}, {"tpot", "tpot_ms", cfg.TPOT}, {"end_to_end", "duration_ms", cfg.EndToEnd}}
}

func validateSLOConfig(cfg SLOConfig) (Population, error) {
	var stream *bool
	first := true
	for _, metric := range sloThresholds(cfg) {
		threshold := metric.threshold
		if threshold == nil {
			continue
		}
		if math.IsNaN(threshold.TargetMS) || math.IsInf(threshold.TargetMS, 0) || threshold.TargetMS <= 0 || threshold.AttainmentPct == nil || *threshold.AttainmentPct < 0 || *threshold.AttainmentPct > 100 || math.IsNaN(*threshold.AttainmentPct) {
			return "", fmt.Errorf("%w: %s requires a positive finite target and attainment within [0,100]", ErrInvalidSLOConfig, metric.name)
		}
		if threshold.Streaming == nil {
			return "", fmt.Errorf("%w: %s.streaming must be explicit on every enabled threshold", ErrInvalidSLOConfig, metric.name)
		}
		if first {
			stream = threshold.Streaming
			first = false
		} else if stream == nil || threshold.Streaming == nil || *stream != *threshold.Streaming {
			return "", fmt.Errorf("%w: all enabled thresholds require the same explicit streaming population", ErrInvalidSLOConfig)
		}
	}
	if stream != nil && *stream {
		return PopulationStreamingGeneration, nil
	}
	return PopulationGeneration, nil
}

func (s *Service) SLO(ctx context.Context, raw Investigation) (*SLOResponse, error) {
	cfg := s.sloConfig.Load()
	if cfg == nil {
		cfg = &SLOConfig{}
	}
	population, err := validateSLOConfig(*cfg)
	if err != nil {
		slog.Warn("invalid SLO configuration", "error", err)
		return nil, err
	}
	raw.Population = population
	investigation, err := ParseInvestigation(raw, time.Now().UTC())
	if err != nil {
		return nil, err
	}
	enabled := sloThresholds(*cfg)
	enabledCount := 0
	var target *float64
	for _, metric := range enabled {
		if metric.threshold == nil {
			continue
		}
		enabledCount++
		if target == nil || *metric.threshold.AttainmentPct < *target {
			value := *metric.threshold.AttainmentPct
			target = &value
		}
	}
	limitations := []string{"queue_timing_not_persisted", "joint_attainment_observational_not_slo_breach_alert"}
	if enabledCount == 0 {
		metrics := notCollectedSLOMetrics()
		meta := s.responseMeta(investigation, 0, nil, nil, nil, []SourceStatus{{Name: "slo", Status: "not_configured", Message: "no SLO thresholds configured"}})
		meta.Coverage.Limitations = limitations
		return &SLOResponse{Attainment: SLOAttainment{Status: "not_configured", Population: population, Metrics: metrics}, Meta: meta}, nil
	}
	aggregate, err := s.querySLO(ctx, investigation, enabled)
	if err != nil {
		return nil, fmt.Errorf("SLO attainment query: %w", err)
	}
	metrics := make(map[string]SLOMetricAttainment, len(enabled)+1)
	metricIndex := 0
	for _, metric := range enabled {
		if metric.threshold == nil {
			continue
		}
		metricMeta := aggregate.metrics[metricIndex]
		observed := attainmentPercentage(metricMeta.SampleCount, aggregate.attaining[metricIndex])
		status := "no_eligible_samples"
		if observed != nil {
			status = "not_met"
			if *observed >= *metric.threshold.AttainmentPct {
				status = "met"
			}
		}
		metrics[metric.name] = SLOMetricAttainment{TargetMS: metric.threshold.TargetMS, TargetAttainmentPct: *metric.threshold.AttainmentPct, ObservedAttainmentPct: observed, AttainingSamples: aggregate.attaining[metricIndex], Status: status, Metric: metricMeta}
		metricIndex++
	}
	for name, metric := range notCollectedSLOMetrics() {
		metrics[name] = metric
	}
	joint := attainmentPercentage(aggregate.eligible, aggregate.attainingJoint)
	status := "no_eligible_samples"
	if joint != nil {
		status = "not_met"
		// Joint attainment is only "met" when the joint percentage clears the
		// strictest configured target AND every sampled metric clears its own
		// target. Comparing the joint percentage against the minimum target
		// alone let a joint result report "met" while a stricter metric
		// objective was failing.
		if *joint >= *target && allSampledMetricsMet(metrics) {
			status = "met"
		}
	} else {
		limitations = append(limitations, "no_eligible_samples")
	}
	limitations = append(limitations, "joint_met_requires_every_sampled_metric_target")
	source := "current"
	if aggregate.denominator == 0 {
		source = "empty"
	}
	meta := s.responseMeta(investigation, aggregate.denominator, aggregate.earliest, aggregate.latest, aggregate.latest, []SourceStatus{{Name: "slo", Status: source}})
	meta.Coverage.Limitations = limitations
	meta.Metrics = make(map[string]MetricMeta, len(metrics))
	for name, metric := range metrics {
		meta.Metrics[name] = metric.Metric
	}
	return &SLOResponse{Attainment: SLOAttainment{Status: status, JointAttainmentPct: joint, AttainingRequests: aggregate.attainingJoint, EligibleRequests: aggregate.eligible, Population: population, TargetAttainmentPct: target, Metrics: metrics}, Meta: meta}, nil
}

func allSampledMetricsMet(metrics map[string]SLOMetricAttainment) bool {
	for _, metric := range metrics {
		if metric.ObservedAttainmentPct == nil {
			continue
		}
		if metric.Status != "met" {
			return false
		}
	}
	return true
}

func attainmentPercentage(denominator, numerator int64) *float64 {
	if denominator == 0 {
		return nil
	}
	value := float64(numerator) * 100 / float64(denominator)
	return &value
}

func notCollectedSLOMetrics() map[string]SLOMetricAttainment {
	return map[string]SLOMetricAttainment{"queue_wait": {Status: "no_eligible_samples", Metric: MetricMeta{Unit: "ms", Population: string(PopulationGeneration), Provenance: ProvenanceNotCollected}}}
}
