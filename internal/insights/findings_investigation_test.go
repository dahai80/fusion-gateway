package insights

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestMigrateToCloudRequiresIndependentDays(t *testing.T) {
	from := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	to := from.Add(7 * 24 * time.Hour)
	oneDay := []hourErrRow{{Day: from, Hour: 3, Total: 100, Errs: 6}}
	require.Empty(t, evalMigrateToCloud(oneDay, from, to))

	recurring := []hourErrRow{
		{Day: from, Hour: 3, Total: 100, Errs: 6},
		{Day: from.Add(24 * time.Hour), Hour: 3, Total: 20, Errs: 2},
	}
	got := evalMigrateToCloud(recurring, from, to)
	require.Len(t, got, 1)
	evidence := got[0].Evidence
	require.Equal(t, 2, evidence.IndependentPeriods)
	require.Equal(t, from, evidence.From)
	require.Equal(t, to, evidence.To)
	require.Equal(t, "UTC", evidence.Timezone)
	require.Equal(t, PopulationGeneration, evidence.Population)
	require.Equal(t, int64(120), evidence.SampleCount)
	require.Equal(t, int64(120), evidence.Denominator)
	require.Equal(t, int64(8), evidence.ErrorCount)
	require.Contains(t, evidence.Limitations, "hour_scope_not_applied_to_explorer")
	require.Contains(t, evidence.Limitations, "no_controlled_latency_routing_alternative")

	recurring[1].Total = 19
	require.Empty(t, evalMigrateToCloud(recurring, from, to))
}

func TestPreloadModelRequiresMinimumPerModelSamplesAndAlternative(t *testing.T) {
	from := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	to := from.Add(7 * 24 * time.Hour)
	insufficient := []localModelRow{{Model: "a", N: 19}, {Model: "b", N: 1}, {Model: "c"}}
	require.Empty(t, evalPreloadModel(insufficient, 0.5, from, to))
	sufficient := []localModelRow{{Model: "a", N: 20}, {Model: "b", N: 20}, {Model: "c", N: 20}}
	got := evalPreloadModel(sufficient, 0.5, from, to)
	require.Len(t, got, 1)
	evidence := got[0].Evidence
	require.Equal(t, int64(60), evidence.SampleCount)
	require.Equal(t, int64(60), evidence.Denominator)
	require.Equal(t, from, evidence.From)
	require.Equal(t, to, evidence.To)
	require.Contains(t, evidence.Limitations, "no_controlled_latency_routing_alternative")
}

func TestFindingEvidenceDrilldown(t *testing.T) {
	ctx, pool, service := newIsolatedInsightsDB(t)
	from := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	to := from.Add(7 * 24 * time.Hour)
	evidence := FindingEvidence{
		QueryAssumptions: []string{"local generation failures"},
		From:             from, To: to, Timezone: "UTC", Population: PopulationGeneration,
		Denominator: 20, SampleCount: 20, ExcludedCount: 0,
		IndependentPeriods: 2, Limitations: []string{"hour_scope_not_applied_to_explorer"},
	}
	_, err := pool.Exec(ctx, `INSERT INTO fg_optimization_findings
        (generated_at, rule, scope, evidence)
        VALUES ($1, 'MIGRATE_TO_CLOUD', '{"backend":"local","hour":3}', $2)`,
		to.Add(time.Hour), evidence)
	require.NoError(t, err)
	response, err := service.FindingsForInvestigation(ctx, Investigation{
		Window: InvestigationWindow{From: from.Format(time.RFC3339), To: to.Add(24 * time.Hour).Format(time.RFC3339),
			Timezone: "UTC", Granularity: "hour"},
		Population: PopulationGeneration,
	}, "", "", 10)
	require.NoError(t, err)
	require.Len(t, response.Findings, 1)
	require.Equal(t, evidence, response.Findings[0].Evidence)
	require.Equal(t, 1, response.Total)
}

func TestLegacyFindingEvidenceDoesNotInventSamples(t *testing.T) {
	ctx, pool, service := newIsolatedInsightsDB(t)
	now := time.Now().UTC()
	_, err := pool.Exec(ctx, `INSERT INTO fg_optimization_findings
        (generated_at, rule, scope, evidence) VALUES ($1, 'KEEP_CLOUD', '{}', '{"requests":100}')`, now)
	require.NoError(t, err)
	investigation := Investigation{Window: InvestigationWindow{
		From: now.Add(-time.Hour).Format(time.RFC3339), To: now.Add(time.Hour).Format(time.RFC3339),
		Timezone: "UTC", Granularity: "hour",
	}}
	response, err := service.FindingsForInvestigation(ctx, investigation, "", "", 10)
	require.NoError(t, err)
	require.Zero(t, response.Findings[0].Evidence.SampleCount)
	require.Contains(t, response.Findings[0].Evidence.Limitations, "legacy_evidence")
}

func TestReplayEvidenceUsesStoredEndpoint(t *testing.T) {
	ctx, pool, service := newIsolatedInsightsDB(t)
	now := time.Now().UTC().Add(-time.Minute)
	_, err := pool.Exec(ctx, `INSERT INTO fg_request_logs
        (ts, id, request_id, endpoint, request_type, model, backend, backend_type, status_code, is_success, is_stream)
        VALUES ($1, '00000000-0000-0000-0000-000000009999', 'req-replay', '/v1/embeddings',
        'embeddings', 'm', 'b', 'local', 200, true, false)`, now)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO fg_request_payloads (id, ts, req_body)
        VALUES ('00000000-0000-0000-0000-000000009999', $1, '{"input":"hello","model":"m"}')`, now)
	require.NoError(t, err)
	evidence, body, err := service.ReplayEvidence(ctx, "00000000-0000-0000-0000-000000009999")
	require.NoError(t, err)
	require.Equal(t, RequestEvidence{OriginalRequestID: "req-replay", Endpoint: "/v1/embeddings"}, evidence)
	require.JSONEq(t, `{"input":"hello","model":"m"}`, string(body))

	_, err = pool.Exec(ctx, `UPDATE fg_request_logs SET endpoint = '' WHERE id = '00000000-0000-0000-0000-000000009999'`)
	require.NoError(t, err)
	_, _, err = service.ReplayEvidence(context.Background(), "00000000-0000-0000-0000-000000009999")
	require.ErrorIs(t, err, ErrReplayEvidenceUnavailable)
}
