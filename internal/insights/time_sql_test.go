package insights

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestSQL_BucketPreservesInstantAcrossNamedTimezone(t *testing.T) {
	ctx, pool, service := newIsolatedInsightsDB(t)
	_, err := pool.Exec(ctx, "SET TIME ZONE 'UTC'")
	require.NoError(t, err)
	at := time.Date(2026, 3, 8, 9, 30, 0, 0, time.UTC)
	_, err = pool.Exec(ctx, `
        INSERT INTO fg_request_logs (ts, id, request_id, endpoint, request_type, model, backend, backend_type,
            status_code, is_success, is_stream, ttft_ms)
        VALUES ($1, '40000000-0000-0000-0000-000000000001', 'bucket-zone', '/v1/chat/completions',
            'chat', 'glm-5', 'cloud', 'vendor', 200, true, true, 100)`, at)
	require.NoError(t, err)
	response, err := service.Latency(ctx, at.Add(-time.Hour).Format(time.RFC3339),
		at.Add(time.Hour).Format(time.RFC3339), "hour", "", "", "", "America/Los_Angeles")
	require.NoError(t, err)
	require.Len(t, response.Series, 1)
	bucket, err := time.Parse(time.RFC3339Nano, response.Series[0].Bucket)
	require.NoError(t, err)
	_, offset := bucket.Zone()
	require.Equal(t, -8*60*60, offset)
	location, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)
	require.True(t, bucket.Equal(time.Date(2026, 3, 8, 1, 0, 0, 0, location)))
	require.Equal(t, "2026-03-08T01:00:00-08:00", response.Series[0].Bucket)
}

func TestErrorLastSeenIsNormalizedToUTC(t *testing.T) {
	ctx, pool, service := newIsolatedInsightsDB(t)
	lastSeen := time.Date(2026, 12, 21, 1, 2, 3, 456000000, time.FixedZone("test", 8*60*60))
	_, err := pool.Exec(ctx, `
        INSERT INTO fg_request_logs (ts, id, request_id, endpoint, request_type, model, backend, backend_type,
            status_code, is_success, is_stream, error_message)
        VALUES ($1, '40000000-0000-0000-0000-000000000002', 'error-zone', '/v1/chat/completions',
            'chat', 'glm-5', 'cloud', 'vendor', 500, false, false, 'failed')`, lastSeen)
	require.NoError(t, err)
	rows, err := service.ErrorBreakdown(ctx, lastSeen.Add(-time.Hour).Format(time.RFC3339),
		lastSeen.Add(time.Hour).Format(time.RFC3339), "all", 10)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	parsed, err := time.Parse(time.RFC3339Nano, rows[0].LastSeen)
	require.NoError(t, err)
	require.True(t, parsed.Equal(lastSeen))
	_, offset := parsed.Zone()
	require.Zero(t, offset)
	require.Equal(t, "2026-12-20T17:02:03.456Z", rows[0].LastSeen)
}
