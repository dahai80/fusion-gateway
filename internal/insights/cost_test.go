package insights

import (
	"encoding/hex"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestPricingIdentityStableAndRateSensitive(t *testing.T) {
	first := map[string]ModelPrice{
		"glm":     {InputPerMTok: 1, OutputPerMTok: 2},
		"glm-4.5": {InputPerMTok: 3, OutputPerMTok: 4},
	}
	second := map[string]ModelPrice{
		"glm-4.5": {InputPerMTok: 3, OutputPerMTok: 4},
		"glm":     {InputPerMTok: 1, OutputPerMTok: 2},
	}
	firstIdentity := PricingIdentity(first)
	require.Len(t, firstIdentity, 64)
	_, err := hex.DecodeString(firstIdentity)
	require.NoError(t, err)
	require.Equal(t, firstIdentity, PricingIdentity(second))
	second["glm"] = ModelPrice{InputPerMTok: 1.5, OutputPerMTok: 2}
	require.NotEqual(t, firstIdentity, PricingIdentity(second))
}

func TestCurrentPriceEstimateUnmatchedIsUnknown(t *testing.T) {
	inputTokens := int64(1_000_000)
	outputTokens := int64(1_000_000)
	estimate := newCurrentPriceEstimate(map[string]ModelPrice{})
	estimate.add(map[string]ModelPrice{}, "unpriced", &inputTokens, &outputTokens, 1)
	require.Nil(t, estimate.Total)
	require.Zero(t, estimate.MatchedRows)
	require.Equal(t, int64(1), estimate.UnmatchedRows)
	require.Equal(t, ProvenanceNotCollected, estimate.Provenance)

	estimate.add(map[string]ModelPrice{"missing": {InputPerMTok: 1}}, "missing", nil, nil, 1)
	require.Equal(t, int64(1), estimate.MissingTokenRows)
}

func TestRecordedCostExcludesUnknownWithoutBackfill(t *testing.T) {
	ctx, pool, service := newIsolatedInsightsDB(t)
	base := time.Date(2026, 12, 20, 10, 15, 0, 0, time.UTC)
	for index, cost := range []*float64{nil, positiveCompareValue(0), positiveCompareValue(1.25)} {
		_, err := pool.Exec(ctx, `
            INSERT INTO fg_request_logs (ts, id, request_id, endpoint, request_type, model, backend, backend_type,
                status_code, is_success, is_stream, input_tokens, output_tokens, total_tokens, cost, api_key_name)
            VALUES ($1, $2, $3, '/v1/chat/completions', 'chat', 'glm-5', 'cloud', 'vendor',
                200, true, false, 1000000, 500000, 1500000, $4, 'team-a')`,
			base.Add(time.Duration(index)*time.Second), fmt.Sprintf("20000000-0000-0000-0000-%012d", index+1),
			fmt.Sprintf("cost-%d", index), cost)
		require.NoError(t, err)
	}
	from := base.Add(-time.Hour).Format(time.RFC3339)
	to := base.Add(time.Hour).Format(time.RFC3339)
	service.SetPricing(map[string]ModelPrice{"glm": {InputPerMTok: 1, OutputPerMTok: 2}})

	overview, err := service.Overview(ctx, from, to, "hour", "llm")
	require.NoError(t, err)
	require.Equal(t, int64(2), overview.Totals.RecordedCost.KnownRows)
	require.Equal(t, int64(1), overview.Totals.RecordedCost.UnknownRows)
	require.Equal(t, int64(3), overview.Totals.RecordedCost.RequestDenominator)
	require.NotNil(t, overview.Totals.RecordedCost.Total)
	require.InDelta(t, 1.25, *overview.Totals.RecordedCost.Total, 0.000001)
	require.NotNil(t, overview.Totals.CurrentPriceEstimate.Total)
	require.InDelta(t, 6, *overview.Totals.CurrentPriceEstimate.Total, 0.000001)
	require.Equal(t, int64(3), overview.Totals.CurrentPriceEstimate.MatchedRows)

	spend, err := service.SpendByKey(ctx, from, to, "llm", 10)
	require.NoError(t, err)
	require.Len(t, spend, 1)
	require.Equal(t, overview.Totals.RecordedCost, spend[0].RecordedCost)
	require.Equal(t, overview.Totals.CurrentPriceEstimate, spend[0].CurrentPriceEstimate)

	summary, err := service.Summary(ctx, from, to, "model", "llm", 10)
	require.NoError(t, err)
	require.Len(t, summary, 1)
	require.Equal(t, overview.Totals.RecordedCost, summary[0].RecordedCost)
	require.Equal(t, overview.Totals.CurrentPriceEstimate, summary[0].CurrentPriceEstimate)

	service.SetPricing(map[string]ModelPrice{"glm": {InputPerMTok: 2, OutputPerMTok: 4}})
	reloaded, err := service.Overview(ctx, from, to, "hour", "llm")
	require.NoError(t, err)
	require.Equal(t, overview.Totals.RecordedCost, reloaded.Totals.RecordedCost)
	require.NotEqual(t, overview.Totals.CurrentPriceEstimate.PricingSnapshot,
		reloaded.Totals.CurrentPriceEstimate.PricingSnapshot)
	require.InDelta(t, 12, *reloaded.Totals.CurrentPriceEstimate.Total, 0.000001)
}
