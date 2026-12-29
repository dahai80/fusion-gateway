package insights

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestSQL_RescuedRequiresSuccessfulFallback(t *testing.T) {
	ctx, pool, service := newIsolatedInsightsDB(t)
	base := time.Date(2026, 12, 20, 10, 15, 0, 0, time.UTC)
	rows := []struct {
		requestID string
		fallback  bool
		success   bool
	}{
		{requestID: "rescued-success", fallback: true, success: true},
		{requestID: "rescued-failed", fallback: true, success: false},
		{requestID: "ordinary-success", fallback: false, success: true},
	}
	for index, row := range rows {
		_, err := pool.Exec(ctx, `
            INSERT INTO fg_request_logs (ts, id, request_id, endpoint, request_type, model, backend, backend_type,
                status_code, is_success, is_stream, fallback_used)
            VALUES ($1, $2, $3, '/v1/chat/completions', 'chat', 'glm-5', 'cloud', 'vendor',
                200, $4, false, $5)`, base.Add(time.Duration(index)*time.Second),
			fmt.Sprintf("30000000-0000-0000-0000-%012d", index+1), row.requestID, row.success, row.fallback)
		require.NoError(t, err)
	}
	for _, event := range []string{"breaker_tripped", "cloud_overflow"} {
		_, err := pool.Exec(ctx, `
            INSERT INTO fg_gateway_events (ts, level, event, detail)
            VALUES ($1, 'warn', $2, '{}'::jsonb)`, base, event)
		require.NoError(t, err)
	}
	from := base.Add(-time.Hour).Format(time.RFC3339)
	to := base.Add(time.Hour).Format(time.RFC3339)
	rescued, err := service.Rescued(ctx, from, to)
	require.NoError(t, err)
	require.Equal(t, int64(1), rescued.RescuedRequests)
	require.Equal(t, int64(1), rescued.BreakerTrips)
	require.Equal(t, int64(1), rescued.CloudOverflows)
	require.Equal(t, int64(2), rescued.Total)

	fallback := true
	search, err := service.Search(ctx, SearchQuery{From: from, To: to, FallbackUsed: &fallback, Limit: 10})
	require.NoError(t, err)
	require.Len(t, search.Rows, 2)
	require.Equal(t, "rescued-failed", search.Rows[0].RequestID)
	require.Equal(t, "rescued-success", search.Rows[1].RequestID)
}
