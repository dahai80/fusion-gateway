package insights

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestSQL_WindowMetadataUsesConsistentAggregateAndFailureCounts(t *testing.T) {
	ctx, pool, service := newIsolatedInsightsDB(t)
	base := time.Date(2026, 12, 21, 1, 0, 0, 0, time.UTC)
	for index := 0; index < 3; index++ {
		_, err := pool.Exec(ctx, `INSERT INTO fg_request_logs (ts, id, request_id, endpoint, request_type, backend, backend_type, model, status_code, is_success, is_stream, input_tokens, output_tokens, error_message) VALUES ($1, $2, $3, '/v1/chat/completions', 'chat', 'mlx-local', 'local', 'test-model', 200, $4, false, 10, 20, $5)`, base.Add(time.Duration(index)*time.Minute), fmt.Sprintf("00000000-0000-0000-0000-000000001%03d", index), fmt.Sprintf("metadata-%d", index), index == 0, fmt.Sprintf("failure-%d", index+1))
		require.NoError(t, err)
	}
	from := base.Format(time.RFC3339)
	to := base.Add(time.Hour).Format(time.RFC3339)

	errorsMeta, err := service.WindowMetadata(ctx, from, to, "all", "backend", 2, "errors")
	require.NoError(t, err)
	require.Equal(t, int64(2), errorsMeta.Coverage.ReturnedRows)
	require.NotNil(t, errorsMeta.Coverage.TotalRows)
	require.Equal(t, int64(2), *errorsMeta.Coverage.TotalRows)

	spendMeta, err := service.WindowMetadata(ctx, from, to, "all", "backend", 1, "spend")
	require.NoError(t, err)
	require.Equal(t, int64(1), spendMeta.Coverage.ReturnedRows)
	require.Equal(t, int64(1), *spendMeta.Coverage.TotalRows)

	summaryMeta, err := service.WindowMetadata(ctx, from, to, "all", "backend", 1, "summary")
	require.NoError(t, err)
	require.Equal(t, int64(1), summaryMeta.Coverage.ReturnedRows)
	require.Equal(t, int64(1), *summaryMeta.Coverage.TotalRows)
}
