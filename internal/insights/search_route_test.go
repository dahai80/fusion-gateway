package insights

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestSearchRouteEvidenceRoundTrip(t *testing.T) {
	ctx, pool, service := newIsolatedInsightsDB(t)
	ts := time.Date(2026, 12, 1, 0, 0, 30, 0, time.UTC)
	_, err := pool.Exec(ctx, `
        INSERT INTO fg_request_logs (ts, id, request_id, endpoint, request_type, is_stream,
            model, model_mapped, backend, backend_type, route_reason, route_receipt,
            status_code, is_success, trace_id, correlation_id, session_id,
            final_model, fallback_used, role, scenario)
        VALUES ($1, '00000000-0000-0000-0000-00000000e001', 'req-route-1',
            '/v1/chat/completions', 'chat', true, 'qwen-requested', 'qwen-mapped',
            'mlx-a', 'local_mlx', 'policy', '{"chosen":"mlx-a","reason":"policy"}',
            200, true, 'trace-route-1', 'corr-route-1', 'sess-route-1',
            'qwen-final', true, 'coding', 'agent')`, ts)
	require.NoError(t, err)
	from := ts.Add(-time.Hour).Format(time.RFC3339)
	to := ts.Add(time.Hour).Format(time.RFC3339)
	response, err := service.Search(ctx, SearchQuery{From: from, To: to, RequestID: "req-route-1"})
	require.NoError(t, err)
	require.Len(t, response.Rows, 1)
	row := response.Rows[0]
	require.Equal(t, "trace-route-1", row.TraceID)
	require.Equal(t, "corr-route-1", row.CorrelationID)
	require.Equal(t, "sess-route-1", row.SessionID)
	require.Equal(t, "policy", row.RouteReason)
	require.Equal(t, `{"chosen":"mlx-a","reason":"policy"}`, row.RouteReceipt)
	require.Equal(t, "local_mlx", row.BackendType)
	require.Equal(t, "qwen-final", row.FinalModel)
	require.Equal(t, "coding", row.Role)
	require.Equal(t, "agent", row.Scenario)
	require.True(t, row.FallbackUsed)
	require.Equal(t, "qwen-mapped", row.ModelMapped)

	for _, exact := range []SearchQuery{
		{From: from, To: to, TraceID: "trace-route-1"},
		{From: from, To: to, CorrelationID: "corr-route-1"},
		{From: from, To: to, SessionID: "sess-route-1"},
	} {
		response, err = service.Search(ctx, exact)
		require.NoError(t, err)
		require.Equal(t, int64(1), response.Total)
	}
	for _, prefix := range []SearchQuery{
		{From: from, To: to, TraceID: "trace-route"},
		{From: from, To: to, CorrelationID: "corr-route"},
	} {
		response, err = service.Search(ctx, prefix)
		require.NoError(t, err)
		require.Zero(t, response.Total, "prefix input must not behave as an exact identifier match")
	}

	var columnCount int
	require.NoError(t, pool.QueryRow(ctx, `
        SELECT count(*) FROM information_schema.columns
        WHERE table_name = 'fg_request_logs' AND column_name = 'route_receipt'`).Scan(&columnCount))
	require.Equal(t, 1, columnCount, "fixture relies on the persisted route_receipt column")
	_ = context.Background()
}
