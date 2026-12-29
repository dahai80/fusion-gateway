package insights

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestReplaySearchLinksRoundTrip(t *testing.T) {
	ctx, pool, service := newIsolatedInsightsDB(t)
	ts := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	_, err := pool.Exec(ctx, `
        INSERT INTO fg_request_logs (ts, id, request_id, endpoint, request_type, is_stream,
            model, backend, backend_type, status_code, is_success, replay_original_request_id, replay_id)
        VALUES
        ($1, '00000000-0000-0000-0000-00000000e011', 'req-original', '/v1/completions', 'chat', false, 'm', 'b', 'local', 200, true, NULL, NULL),
        ($1, '00000000-0000-0000-0000-00000000e012', 'req-replay-new', '/v1/completions', 'chat', false, 'm', 'b', 'local', 200, true, 'req-original', 'replay-123'),
        ($1, '00000000-0000-0000-0000-00000000e013', 'req-unrelated', '/v1/completions', 'chat', false, 'm', 'b', 'local', 200, true, NULL, NULL)`, ts)
	require.NoError(t, err)
	window := func(id string) SearchQuery {
		return SearchQuery{From: ts.Add(-time.Hour).Format(time.RFC3339), To: ts.Add(time.Hour).Format(time.RFC3339), RequestID: id}
	}
	original, err := service.Search(ctx, window("req-original"))
	require.NoError(t, err)
	require.Len(t, original.Rows, 1)
	require.Equal(t, "req-replay-new", original.Rows[0].ReplayRequestID)
	require.Equal(t, "linked", original.Rows[0].ReplayLinkStatus)
	require.Equal(t, int64(1), original.Total)

	filtered, err := service.Search(ctx, SearchQuery{
		From: ts.Add(-time.Hour).Format(time.RFC3339), To: ts.Add(time.Hour).Format(time.RFC3339),
		ProjectID: "shared-filter-project", RequestID: "req-original", Q: "req",
	})
	require.NoError(t, err)
	require.Empty(t, filtered.Rows)
	require.Zero(t, filtered.Total)

	replay, err := service.Search(ctx, window("req-replay-new"))
	require.NoError(t, err)
	require.Len(t, replay.Rows, 1)
	require.Equal(t, "req-original", replay.Rows[0].ReplayOriginalRequestID)
	require.Equal(t, "linked", replay.Rows[0].ReplayLinkStatus)

	unrelated, err := service.Search(ctx, window("req-unrelated"))
	require.NoError(t, err)
	require.Len(t, unrelated.Rows, 1)
	require.Equal(t, "not_linked", unrelated.Rows[0].ReplayLinkStatus)
	require.Empty(t, unrelated.Rows[0].ReplayRequestID)
}

func TestReplaySearchPendingWhileNewRequestIsNotPersisted(t *testing.T) {
	ctx, pool, service := newIsolatedInsightsDB(t)
	ts := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	_, err := pool.Exec(ctx, `
        INSERT INTO fg_request_logs (ts, id, request_id, endpoint, request_type, is_stream,
            model, backend, backend_type, status_code, is_success, replay_original_request_id, replay_id)
        VALUES
        ($1, '00000000-0000-0000-0000-00000000e022', 'req-replay-new', '/v1/chat/completions', 'chat', false, 'm', 'b', 'local', 200, true, 'req-not-yet-persisted', 'replay-123')`, ts)
	require.NoError(t, err)
	response, err := service.Search(ctx, SearchQuery{
		From: ts.Add(-time.Hour).Format(time.RFC3339), To: ts.Add(time.Hour).Format(time.RFC3339),
		RequestID: "req-replay-new",
	})
	require.NoError(t, err)
	require.Len(t, response.Rows, 1)
	require.Equal(t, "pending", response.Rows[0].ReplayLinkStatus)
}
