package insights

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestSQL_LatencyPercentilePopulationSamplesAndExclusions(t *testing.T) {
	ctx, pool, service := newIsolatedInsightsDB(t)
	from := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	durations := []int{10, 20, 30, 40, 50}
	for index, duration := range durations {
		_, err := pool.Exec(ctx, `INSERT INTO fg_request_logs (ts, id, request_id, endpoint, request_type, model, backend, backend_type, status_code, is_success, is_stream, ttft_ms, tpot_ms, duration_ms, output_tokens)
			VALUES ($1, $2, $3, '/v1/chat/completions', 'chat', 'model', 'backend', 'local', 200, true, false, $4, $5, $6, 100)`,
			from.Add(time.Duration(index)*time.Minute), fmt.Sprintf("00000000-0000-0000-0000-000000000%03d", index+1),
			fmt.Sprintf("latency-%d", index), duration*2, duration/2, duration)
		require.NoError(t, err)
	}
	_, err := pool.Exec(ctx, `INSERT INTO fg_request_logs (ts, id, request_id, endpoint, request_type, model, backend, backend_type, status_code, is_success, is_stream)
		VALUES ($1, '00000000-0000-0000-0000-000000000006', 'null-duration', '/v1/chat/completions', 'chat', 'model', 'backend', 'local', 200, true, false)`, from.Add(10*time.Minute))
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO fg_request_logs (ts, id, request_id, endpoint, request_type, model, backend, backend_type, status_code, is_success, is_stream, duration_ms)
		VALUES ($1, '00000000-0000-0000-0000-000000000007', 'non-generation', '/health', 'health', '', '', '', 200, true, false, 999)`, from.Add(20*time.Minute))
	require.NoError(t, err)
	response, err := service.Latency(ctx, from.Format(time.RFC3339), from.Add(time.Hour).Format(time.RFC3339), "hour", "", "", "", "UTC")
	require.NoError(t, err)
	require.Equal(t, int64(6), response.Meta.Coverage.ReturnedRows)
	require.Equal(t, 10, response.Meta.Coverage.LatestSampleAt.Minute())
	require.NotNil(t, response.Meta.Coverage.LatestPersistedAt)
	require.Equal(t, 10, response.Meta.Coverage.LatestPersistedAt.Minute())
	require.Equal(t, int64(1), response.Meta.Metrics["duration_p50_ms"].ExcludedCount)
	require.Equal(t, "generation", string(response.Meta.Investigation.Population))
	for _, metric := range []string{"ttft_p50_ms", "ttft_p95_ms", "ttft_p99_ms", "tpot_p50_ms", "tpot_p95_ms", "tpot_p99_ms", "duration_p50_ms", "duration_p95_ms", "duration_p99_ms"} {
		meta, exists := response.Meta.Metrics[metric]
		require.True(t, exists, metric)
		if strings.HasPrefix(metric, "ttft_") {
			require.Equal(t, PopulationStreamingGeneration, Population(meta.Population), metric)
			require.Zero(t, meta.Denominator, metric)
			require.Zero(t, meta.SampleCount, metric)
			require.Zero(t, meta.ExcludedCount, metric)
			require.Equal(t, ProvenanceNotCollected, meta.Provenance, metric)
			continue
		}
		require.Equal(t, "generation", meta.Population, metric)
		require.Equal(t, int64(6), meta.Denominator)
		require.Equal(t, int64(5), meta.SampleCount)
		require.Equal(t, int64(1), meta.ExcludedCount)
		require.Equal(t, ProvenanceMeasured, meta.Provenance)
	}
	require.Equal(t, "ms", response.Meta.Metrics["duration_p50_ms"].Unit)
	require.Equal(t, int64(5), response.Series[0].DurationSamples)
	require.Equal(t, int64(6), response.Series[0].Requests)
	require.Equal(t, 30.0, *response.Series[0].P50MS)
}

func TestSQL_LatencyFiltersApplyToPercentilePopulationAndCoverage(t *testing.T) {
	ctx, pool, service := newIsolatedInsightsDB(t)
	ts := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	_, err := pool.Exec(ctx, `INSERT INTO fg_request_logs (ts, id, request_id, endpoint, request_type, model, backend, backend_type, status_code, is_success, is_stream, duration_ms)
		VALUES ($1, '00000000-0000-0000-0000-000000000011', 'matching', '/v1/chat/completions', 'chat', 'model-a', 'backend-a', 'local', 200, true, false, 100)`, ts)
	require.NoError(t, err)
	response, err := service.Latency(ctx, ts.Format(time.RFC3339), ts.Add(time.Hour).Format(time.RFC3339), "hour", "backend-b", "", "", "UTC")
	require.NoError(t, err)
	require.Empty(t, response.Series)
	require.Zero(t, response.Meta.Coverage.ReturnedRows)
	require.Nil(t, response.Meta.Coverage.LatestSampleAt)
	require.Equal(t, "empty", response.Meta.Sources[0].Status)
	require.Zero(t, response.Meta.Metrics["duration_p50_ms"].Denominator)
	require.Zero(t, response.Meta.Metrics["duration_p50_ms"].SampleCount)
	require.Equal(t, ProvenanceNotCollected, response.Meta.Metrics["duration_p50_ms"].Provenance)
}

func TestSQL_LatencyTTFTExcludesNonStreamingGeneration(t *testing.T) {
	ctx, pool, service := newIsolatedInsightsDB(t)
	ts := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	for index, stream := range []bool{false, true} {
		_, err := pool.Exec(ctx, `INSERT INTO fg_request_logs (ts, id, request_id, endpoint, request_type, model, backend, backend_type, status_code, is_success, is_stream, ttft_ms, duration_ms)
			VALUES ($1, $2, $3, '/v1/chat/completions', 'chat', 'model', 'backend', 'local', 200, true, $4, 25, 100)`,
			ts.Add(time.Duration(index)*time.Minute), fmt.Sprintf("20000000-0000-0000-0000-00000000000%d", index), fmt.Sprintf("stream-%v", stream), stream)
		require.NoError(t, err)
	}
	response, err := service.Latency(ctx, ts.Format(time.RFC3339), ts.Add(time.Hour).Format(time.RFC3339), "hour", "", "", "", "UTC")
	require.NoError(t, err)
	require.Len(t, response.Series, 1)
	require.Equal(t, int64(2), response.Series[0].Requests)
	require.Equal(t, int64(1), response.Series[0].TTFTSamples)
	require.Equal(t, PopulationStreamingGeneration, Population(response.Meta.Metrics["ttft_p50_ms"].Population))
	require.Equal(t, int64(1), response.Meta.Metrics["ttft_p50_ms"].Denominator)
}

func TestSQL_LatencyEmptyPercentilesRemainNull(t *testing.T) {
	ctx, pool, service := newIsolatedInsightsDB(t)
	ts := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	_, err := pool.Exec(ctx, `INSERT INTO fg_request_logs (ts, id, request_id, endpoint, request_type, model, backend, backend_type, status_code, is_success, is_stream)
		VALUES ($1, '00000000-0000-0000-0000-000000000010', 'no-metrics', '/v1/chat/completions', 'chat', 'model', 'backend', 'local', 200, true, false)`, ts)
	require.NoError(t, err)
	response, err := service.Latency(ctx, ts.Format(time.RFC3339), ts.Add(time.Hour).Format(time.RFC3339), "hour", "", "", "", "UTC")
	require.NoError(t, err)
	require.Nil(t, response.Series[0].P50MS)
	require.Nil(t, response.Series[0].P95MS)
	require.Nil(t, response.Series[0].P99MS)
	require.Nil(t, response.Series[0].TTFTP50MS)
	require.Nil(t, response.Series[0].TPOTP50MS)
	require.Zero(t, response.Series[0].DurationSamples)
	require.Equal(t, int64(1), response.Series[0].Requests)
	require.Equal(t, int64(1), response.Meta.Metrics["duration_p50_ms"].ExcludedCount)
}
