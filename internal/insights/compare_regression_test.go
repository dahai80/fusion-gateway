package insights

import (
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

type compareFixtureRow struct {
	backend      string
	backendType  string
	model        string
	ts           time.Time
	inputTokens  int
	outputTokens int
	ttftMS       *float64
	tpotMS       *float64
	tokensPerSec *float64
	cost         *float64
}

func seedCompareRows(t *testing.T, pool *pgxpool.Pool, rows []compareFixtureRow) {
	t.Helper()
	for index, row := range rows {
		_, err := pool.Exec(t.Context(), `
            INSERT INTO fg_request_logs (ts, id, request_id, endpoint, request_type, model, backend, backend_type,
                status_code, is_success, is_stream, input_tokens, output_tokens, total_tokens,
                ttft_ms, tpot_ms, tokens_per_sec, cost)
            VALUES ($1, $2, $3, '/v1/chat/completions', 'chat', $4, $5, $6,
                200, true, true, $7, $8, $7::int + $8::int, $9, $10, $11, $12)`,
			row.ts, fmt.Sprintf("10000000-0000-0000-0000-%012d", index+1), fmt.Sprintf("compare-%d", index),
			row.model, row.backend, row.backendType, row.inputTokens, row.outputTokens,
			row.ttftMS, row.tpotMS, row.tokensPerSec, row.cost)
		require.NoError(t, err)
	}
}

func compareFixtureTimestamp(hour int) time.Time {
	return time.Date(2026, 12, 20, hour, 15, 0, 0, time.UTC)
}

func positiveCompareValue(value float64) *float64 {
	return &value
}

func compareFixture(backend, backendType, model string, hour int) compareFixtureRow {
	return compareFixtureRow{backend: backend, backendType: backendType, model: model,
		ts: compareFixtureTimestamp(hour), inputTokens: 100, outputTokens: 20,
		ttftMS: positiveCompareValue(50), tpotMS: positiveCompareValue(10), tokensPerSec: positiveCompareValue(25)}
}

func compareWindow(hour int) (string, string) {
	return time.Date(2026, 12, 20, hour-1, 0, 0, 0, time.UTC).Format(time.RFC3339),
		time.Date(2026, 12, 20, hour+1, 0, 0, 0, time.UTC).Format(time.RFC3339)
}

func TestSQL_CompareEmptyOverlapReturnsNoRows(t *testing.T) {
	ctx, pool, service := newIsolatedInsightsDB(t)
	seedCompareRows(t, pool, []compareFixtureRow{
		compareFixture("shared", "local", "m1", 10),
		compareFixture("shared", "cloud", "m2", 11),
	})
	from, to := compareWindow(11)
	response, err := service.Compare(ctx, from, to, "", 0, 0, true)
	require.NoError(t, err)
	require.NotNil(t, response.Rows)
	require.Empty(t, response.Rows)
	require.NotNil(t, response.SharedBuckets)
	require.Empty(t, response.SharedBuckets)
	require.NotNil(t, response.BreakerTrips)
	require.Empty(t, response.BreakerTrips)
}

func TestSQL_CompareSingleGroupOverlapStillAggregates(t *testing.T) {
	ctx, pool, service := newIsolatedInsightsDB(t)
	seedCompareRows(t, pool, []compareFixtureRow{compareFixture("solo", "local", "m1", 10)})
	from, to := compareWindow(10)
	response, err := service.Compare(ctx, from, to, "", 0, 0, true)
	require.NoError(t, err)
	require.Len(t, response.Rows, 1)
	require.Len(t, response.SharedBuckets, 1)
	require.Equal(t, compareFixtureTimestamp(10).Truncate(time.Hour).Unix(), response.SharedBuckets[0].Unix())
}

func TestSQL_CompareOverlapGroupIdentityIncludesBackendType(t *testing.T) {
	ctx, pool, service := newIsolatedInsightsDB(t)
	seedCompareRows(t, pool, []compareFixtureRow{
		compareFixture("shared", "local", "same-model", 10),
		compareFixture("shared", "cloud", "same-model", 10),
		compareFixture("shared", "local", "same-model", 11),
		compareFixture("shared", "cloud", "same-model", 11),
	})
	from, to := compareWindow(11)
	response, err := service.Compare(ctx, from, to, "", 0, 0, true)
	require.NoError(t, err)
	require.Len(t, response.SharedBuckets, 2)
	for _, row := range response.Rows {
		require.Equal(t, int64(2), row.Requests)
	}
}

func TestSQL_CompareComparabilityEvidence(t *testing.T) {
	ctx, pool, service := newIsolatedInsightsDB(t)
	first := compareFixture("local", "apple", "m1", 10)
	second := compareFixture("local", "apple", "m1", 10)
	second.inputTokens = 1000
	second.outputTokens = 500
	second.ttftMS = nil
	third := compareFixture("cloud", "vendor", "m2", 10)
	third.inputTokens = 200
	third.outputTokens = 50
	seedCompareRows(t, pool, []compareFixtureRow{first, second, third})
	from, to := compareWindow(10)
	response, err := service.Compare(ctx, from, to, "", 0, 0, true)
	require.NoError(t, err)
	require.Len(t, response.Rows, 2)
	require.Equal(t, int64(1), response.ExcludedRows)
	require.Equal(t, int64(2), response.Meta.Coverage.ReturnedRows)
	require.NotZero(t, response.Meta.GeneratedAt)
	require.Equal(t, PopulationGenerationWithTTFT, response.Meta.Investigation.Population)
	require.NotEmpty(t, response.ComparabilityLimits)
	for _, row := range response.Rows {
		require.NotZero(t, row.InputTokenMin)
		require.NotZero(t, row.InputTokenMax)
		require.NotZero(t, row.OutputTokenMin)
		require.NotZero(t, row.OutputTokenMax)
		require.NotZero(t, row.TTFTSamples)
	}
}

func TestSQL_CompareMetricSamplesAndUnknownCost(t *testing.T) {
	ctx, pool, service := newIsolatedInsightsDB(t)
	first := compareFixture("local", "apple", "m1", 10)
	first.tpotMS = nil
	first.tokensPerSec = nil
	first.cost = positiveCompareValue(0)
	second := compareFixture("local", "apple", "m1", 10)
	second.tpotMS = nil
	second.tokensPerSec = nil
	unknownOnly := compareFixture("cloud", "vendor", "m2", 10)
	unknownOnly.tpotMS = nil
	unknownOnly.tokensPerSec = nil
	ineligible := compareFixture("cloud", "vendor", "m2", 10)
	ineligible.ttftMS = nil
	ineligible.tpotMS = nil
	ineligible.tokensPerSec = nil
	seedCompareRows(t, pool, []compareFixtureRow{first, second, unknownOnly, ineligible})
	from, to := compareWindow(10)
	response, err := service.Compare(ctx, from, to, "", 0, 0, false)
	require.NoError(t, err)
	require.Len(t, response.Rows, 2)
	var row CompareRow
	var emptyRow CompareRow
	for _, candidate := range response.Rows {
		if candidate.Backend == "local" {
			row = candidate
		} else {
			emptyRow = candidate
		}
	}
	require.NotNil(t, emptyRow.TTFTP50MS)
	require.Nil(t, emptyRow.TPOTP50MS)
	require.Nil(t, emptyRow.TokensPerSec)
	require.Equal(t, int64(1), emptyRow.TTFTSamples)
	require.Equal(t, int64(2), row.TTFTSamples)
	require.Zero(t, row.TPOTSamples)
	require.Zero(t, row.ThroughputSamples)
	require.Nil(t, row.TPOTP50MS)
	require.Nil(t, row.TPOTP95MS)
	require.Nil(t, row.TokensPerSec)
	require.Equal(t, int64(1), row.RecordedCost.UnknownRows)
	require.Equal(t, int64(1), row.RecordedCost.KnownRows)
	require.Equal(t, int64(2), row.RecordedCost.RequestDenominator)
	require.NotNil(t, row.RecordedCost.Total)
	require.Zero(t, *row.RecordedCost.Total)
	emptyResponse, err := service.Compare(ctx, from, to, "missing-project", 0, 0, false)
	require.NoError(t, err)
	require.Empty(t, emptyResponse.Rows)
	require.NotNil(t, emptyResponse.SharedBuckets)
}
