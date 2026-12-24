package insights

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

func sloFloat(value float64) *float64 { return &value }

func sloInvestigation() Investigation {
	return Investigation{Window: InvestigationWindow{Period: "24h", Granularity: "hour"}}
}
func sloBool(value bool) *bool { return &value }

func sloThreshold(target float64, streaming *bool) *SLOThreshold {
	return &SLOThreshold{TargetMS: target, AttainmentPct: sloFloat(95), Streaming: streaming}
}

func configuredSLO() SLOConfig {
	return SLOConfig{TTFT: sloThreshold(500, sloBool(true)), TPOT: sloThreshold(20, sloBool(true)), EndToEnd: sloThreshold(2000, sloBool(true))}
}

func seedSLORows(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	at := time.Now().UTC().Add(-time.Minute)
	rows := []struct {
		id       string
		stream   bool
		ttft     any
		tpot     any
		duration any
	}{
		{"a", true, 100, 10, 1000},
		{"b", true, 600, 10, 1000},
		{"c", true, 100, 30, 1000},
		{"d", true, 100, 10, 2500},
		{"e", true, nil, 10, 1000},
		{"f", false, 50, 5, 500},
	}
	for _, row := range rows {
		_, err := pool.Exec(t.Context(), `INSERT INTO fg_request_logs
            (ts, id, request_id, endpoint, request_type, model, backend, backend_type, status_code, is_success, is_stream, ttft_ms, tpot_ms, duration_ms)
            VALUES ($1, $2, $3, '/v1/chat/completions', 'chat', 'm', 'b', 'local', 200, true, $4, $5::real, $6::real, $7::real)`,
			at, fmt.Sprintf("00000000-0000-0000-0000-%012s", row.id), "slo-"+row.id, row.stream, row.ttft, row.tpot, row.duration)
		require.NoError(t, err)
	}
	_, err := pool.Exec(t.Context(), `INSERT INTO fg_request_logs
        (ts, id, request_id, endpoint, request_type, model, backend, backend_type, status_code, is_success, is_stream, ttft_ms, tpot_ms, duration_ms)
        VALUES ($1, '00000000-0000-0000-0000-000000000099', 'health', '/health', 'health', '', '', '', 200, true, true, 1, 1, 1)`, at)
	require.NoError(t, err)
}

func TestSLOJointAttainmentUsesOneRequestPopulation(t *testing.T) {
	ctx, pool, service := newIsolatedInsightsDB(t)
	seedSLORows(t, pool)
	service.SetSLOConfig(configuredSLO())
	response, err := service.SLO(ctx, sloInvestigation())
	require.NoError(t, err)
	attainment := response.Attainment
	require.Equal(t, PopulationStreamingGeneration, attainment.Population)
	require.NotNil(t, response.Meta.Coverage.TotalRows)
	require.Equal(t, int64(5), *response.Meta.Coverage.TotalRows)
	require.Equal(t, int64(4), attainment.EligibleRequests)
	require.Equal(t, int64(1), attainment.AttainingRequests)
	require.NotNil(t, attainment.JointAttainmentPct)
	require.InDelta(t, 25, *attainment.JointAttainmentPct, 0.0001)
	require.NotNil(t, attainment.TargetAttainmentPct)
	require.Equal(t, 95.0, *attainment.TargetAttainmentPct)
	require.Equal(t, "not_met", attainment.Status)
	expected := map[string]struct {
		samples, excluded, attaining int64
		observed                     float64
	}{"ttft": {4, 1, 3, 75}, "tpot": {5, 0, 4, 80}, "end_to_end": {5, 0, 4, 80}}
	for name, want := range expected {
		metric := attainment.Metrics[name]
		require.Equal(t, 95.0, metric.TargetAttainmentPct)
		require.Equal(t, want.samples, metric.Metric.SampleCount)
		require.Equal(t, int64(5), metric.Metric.Denominator)
		require.Equal(t, want.excluded, metric.Metric.ExcludedCount)
		require.Equal(t, want.attaining, metric.AttainingSamples)
		require.NotNil(t, metric.ObservedAttainmentPct)
		require.Equal(t, want.observed, *metric.ObservedAttainmentPct)
		require.Equal(t, "not_met", metric.Status)
		require.Equal(t, ProvenanceMeasured, metric.Metric.Provenance)
		require.Equal(t, "ms", metric.Metric.Unit)
	}
	require.Contains(t, response.Meta.Coverage.Limitations, "joint_attainment_observational_not_slo_breach_alert")
	require.Equal(t, attainment.Metrics["queue_wait"].Metric.Provenance, ProvenanceNotCollected)
	require.Nil(t, attainment.Metrics["queue_wait"].ObservedAttainmentPct)
	require.Contains(t, response.Meta.Coverage.Limitations, "queue_timing_not_persisted")
	encoded, err := json.Marshal(attainment.Metrics["ttft"])
	require.NoError(t, err)
	require.Contains(t, string(encoded), `"observed_attainment_pct":75`)
	require.Contains(t, string(encoded), `"target_attainment_pct":95`)
}

func TestSLOJointEligibilityChangesWithEnabledMeasurements(t *testing.T) {
	ctx, pool, service := newIsolatedInsightsDB(t)
	seedSLORows(t, pool)
	cfg := configuredSLO()
	cfg.TPOT = nil
	cfg.TTFT = sloThreshold(700, sloBool(true))
	service.SetSLOConfig(cfg)
	response, err := service.SLO(ctx, sloInvestigation())
	require.NoError(t, err)
	require.Equal(t, int64(4), response.Attainment.EligibleRequests)
	require.Equal(t, int64(3), response.Attainment.AttainingRequests)
	require.Equal(t, 75.0, *response.Attainment.JointAttainmentPct)
}

func TestSLOExplicitStreamPopulation(t *testing.T) {
	ctx, pool, service := newIsolatedInsightsDB(t)
	seedSLORows(t, pool)
	service.SetSLOConfig(SLOConfig{TTFT: sloThreshold(500, sloBool(false))})
	response, err := service.SLO(ctx, sloInvestigation())
	require.NoError(t, err)
	require.Equal(t, PopulationGeneration, response.Attainment.Population)
	require.Equal(t, int64(1), response.Attainment.EligibleRequests)
	require.Equal(t, int64(1), response.Attainment.AttainingRequests)
	require.Equal(t, 100.0, *response.Attainment.JointAttainmentPct)
	require.Equal(t, "met", response.Attainment.Status)
}

func TestSLOSingleThresholdRequiresExplicitStreaming(t *testing.T) {
	_, _, service := newIsolatedInsightsDB(t)
	service.SetSLOConfig(SLOConfig{TTFT: sloThreshold(500, nil)})
	_, err := service.SLO(context.Background(), sloInvestigation())
	require.ErrorIs(t, err, ErrInvalidSLOConfig)
}

func TestSLOStreamPopulationConflicts(t *testing.T) {
	_, _, service := newIsolatedInsightsDB(t)
	service.SetSLOConfig(SLOConfig{TTFT: sloThreshold(500, sloBool(true)), TPOT: sloThreshold(20, sloBool(false))})
	_, err := service.SLO(context.Background(), Investigation{})
	require.ErrorIs(t, err, ErrInvalidSLOConfig)
	service.SetSLOConfig(SLOConfig{TTFT: sloThreshold(500, nil), TPOT: sloThreshold(20, sloBool(true))})
	_, err = service.SLO(context.Background(), Investigation{})
	require.ErrorIs(t, err, ErrInvalidSLOConfig)
}

func TestSLOUnconfiguredNeverClaimsHealthOrBreach(t *testing.T) {
	ctx, _, service := newIsolatedInsightsDB(t)
	service.SetSLOConfig(SLOConfig{})
	response, err := service.SLO(ctx, sloInvestigation())
	require.NoError(t, err)
	require.Equal(t, "not_configured", response.Attainment.Status)
	require.Nil(t, response.Attainment.JointAttainmentPct)
	require.Nil(t, response.Attainment.TargetAttainmentPct)
	require.Zero(t, response.Attainment.EligibleRequests)
	require.Zero(t, response.Attainment.AttainingRequests)
	require.Equal(t, "not_configured", response.Meta.Sources[0].Status)
	require.Nil(t, response.Meta.Sources[0].LastSuccessAt)
	require.Equal(t, "slo", response.Meta.Sources[0].Name)
	require.Equal(t, ProvenanceNotCollected, response.Attainment.Metrics["queue_wait"].Metric.Provenance)
}

func TestSLONoEligibleSamplesIsNotHundredPercent(t *testing.T) {
	ctx, _, service := newIsolatedInsightsDB(t)
	service.SetSLOConfig(configuredSLO())
	response, err := service.SLO(ctx, sloInvestigation())
	require.NoError(t, err)
	require.Equal(t, "no_eligible_samples", response.Attainment.Status)
	require.Nil(t, response.Attainment.JointAttainmentPct)
	require.Zero(t, response.Attainment.EligibleRequests)
	require.Zero(t, response.Attainment.AttainingRequests)
	for _, name := range []string{"ttft", "tpot", "end_to_end"} {
		require.Equal(t, "no_eligible_samples", response.Attainment.Metrics[name].Status)
		require.Nil(t, response.Attainment.Metrics[name].ObservedAttainmentPct)
	}
	require.Contains(t, response.Meta.Coverage.Limitations, "no_eligible_samples")
}

func TestSLOValidationRejectsNonFiniteTargets(t *testing.T) {
	for _, target := range []float64{0, -1, math.NaN(), math.Inf(1)} {
		service := &Service{}
		service.SetSLOConfig(SLOConfig{TTFT: sloThreshold(target, sloBool(true))})
		_, err := service.SLO(context.Background(), Investigation{})
		require.ErrorIs(t, err, ErrInvalidSLOConfig)
	}
}
