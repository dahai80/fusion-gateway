package insights

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

func TestSearchRowJSONPreservesNullAndMeasuredZero(t *testing.T) {
	unknown := SearchRow{CostState: "unknown"}
	encoded, err := json.Marshal(unknown)
	require.NoError(t, err)
	require.JSONEq(t, `{"id":"","ts":"","request_id":"","endpoint":"","is_stream":false,"model":"","backend":"","backend_type":"","fallback_used":false,"status_code":0,"is_success":false,"input_tokens":0,"output_tokens":0,"total_tokens":0,"cost":null,"cost_state":"unknown","duration_ms":null,"ttft_ms":null,"tpot_ms":null,"chunk_count":0,"tokens_per_sec":null,"contains_pii":false,"replay_link_status":""}`, string(encoded))
	zero := 0.0
	measured := SearchRow{Cost: &zero, CostState: "recorded"}
	encoded, err = json.Marshal(measured)
	require.NoError(t, err)
	var decoded map[string]any
	require.NoError(t, json.Unmarshal(encoded, &decoded))
	require.Equal(t, float64(0), decoded["cost"])
	require.Equal(t, "recorded", decoded["cost_state"])
}

func seedSearchTriStateRows(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	timestamp := time.Now().UTC().Add(-time.Hour)
	combinations := [][2]bool{{false, false}, {false, true}, {true, false}, {true, true}}
	for index, combination := range combinations {
		var cost *float64
		var timing *float32
		if index == 1 {
			value := 0.0
			cost = &value
			timingValue := float32(0)
			timing = &timingValue
		}
		_, err := pool.Exec(t.Context(), `
            INSERT INTO fg_request_logs (ts, id, request_id, endpoint, request_type, model, backend, backend_type,
                status_code, is_success, is_stream, cost, duration_ms, ttft_ms, tpot_ms, tokens_per_sec,
                trace_id, correlation_id, session_id, final_model, route_reason, fallback_used, role, scenario, project_id)
            VALUES ($1, $2, $3, '/v1/chat/completions', 'chat', 'model-exact', 'backend-exact', 'local',
                200, $4, $5, $6::numeric, $7::real, $7::real, $7::real, $7::real,
                'trace-exact', 'correlation-exact', 'session-exact', 'final-exact', 'route-exact', $8,
                'role-exact', 'scenario-exact', 'project-exact')`,
			timestamp, fmt.Sprintf("00000000-0000-0000-0000-%012d", index+1),
			fmt.Sprintf("request-exact-%d", index), combination[1], combination[0], cost, timing, index == 2)
		require.NoError(t, err)
	}
}

func TestSQL_SearchTriStateFilters(t *testing.T) {
	ctx, pool, service := newIsolatedInsightsDB(t)
	seedSearchTriStateRows(t, pool)
	query := SearchQuery{Limit: 20}
	response, err := service.Search(ctx, query)
	require.NoError(t, err)
	require.Equal(t, int64(4), response.Total)
	for _, stream := range []bool{false, true} {
		for _, success := range []bool{false, true} {
			stream, success := stream, success
			t.Run(fmt.Sprintf("stream=%t/success=%t", stream, success), func(t *testing.T) {
				response, err := service.Search(ctx, SearchQuery{IsStream: &stream, IsSuccess: &success, Limit: 20})
				require.NoError(t, err)
				require.Equal(t, int64(1), response.Total)
				require.Len(t, response.Rows, 1)
				require.Equal(t, stream, response.Rows[0].IsStream)
				require.Equal(t, success, response.Rows[0].IsSuccess)
			})
		}
	}
	for _, value := range []bool{false, true} {
		value := value
		response, err := service.Search(ctx, SearchQuery{IsStream: &value, Limit: 20})
		require.NoError(t, err)
		require.Equal(t, int64(2), response.Total)
		for _, row := range response.Rows {
			require.Equal(t, value, row.IsStream)
		}
		response, err = service.Search(ctx, SearchQuery{IsSuccess: &value, Limit: 20})
		require.NoError(t, err)
		require.Equal(t, int64(2), response.Total)
		for _, row := range response.Rows {
			require.Equal(t, value, row.IsSuccess)
		}
	}
}

func TestSQL_SearchExactEvidenceFilters(t *testing.T) {
	ctx, pool, service := newIsolatedInsightsDB(t)
	seedSearchTriStateRows(t, pool)
	falseValue := false
	cases := []struct {
		name  string
		exact SearchQuery
		near  SearchQuery
	}{
		{"request", SearchQuery{RequestID: "request-exact-0"}, SearchQuery{RequestID: "request-exact"}},
		{"trace", SearchQuery{TraceID: "trace-exact"}, SearchQuery{TraceID: "trace"}},
		{"correlation", SearchQuery{CorrelationID: "correlation-exact"}, SearchQuery{CorrelationID: "correlation"}},
		{"session", SearchQuery{SessionID: "session-exact"}, SearchQuery{SessionID: "session"}},
		{"final model", SearchQuery{FinalModel: "final-exact"}, SearchQuery{FinalModel: "final"}},
		{"backend type", SearchQuery{BackendType: "local"}, SearchQuery{BackendType: "loc"}},
		{"route reason", SearchQuery{RouteReason: "route-exact"}, SearchQuery{RouteReason: "route"}},
		{"role", SearchQuery{Role: "role-exact"}, SearchQuery{Role: "role"}},
		{"scenario", SearchQuery{Scenario: "scenario-exact"}, SearchQuery{Scenario: "scenario"}},
		{"project", SearchQuery{ProjectID: "project-exact"}, SearchQuery{ProjectID: "project"}},
		{"fallback", SearchQuery{FallbackUsed: &falseValue}, SearchQuery{FallbackUsed: &falseValue, RequestID: "request-exact-2"}},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			test.exact.Limit = 20
			response, err := service.Search(ctx, test.exact)
			require.NoError(t, err)
			require.NotZero(t, response.Total)
			test.near.Limit = 20
			response, err = service.Search(ctx, test.near)
			require.NoError(t, err)
			require.Zero(t, response.Total)
		})
	}
}

func TestSQL_SearchPreservesUnknownAndMeasuredZero(t *testing.T) {
	ctx, pool, service := newIsolatedInsightsDB(t)
	seedSearchTriStateRows(t, pool)
	response, err := service.Search(ctx, SearchQuery{Limit: 20})
	require.NoError(t, err)
	var unknownIndex, zeroIndex = -1, -1
	for index, row := range response.Rows {
		switch row.RequestID {
		case "request-exact-0":
			unknownIndex = index
		case "request-exact-1":
			zeroIndex = index
		}
	}
	require.NotEqual(t, -1, unknownIndex)
	require.NotEqual(t, -1, zeroIndex)
	require.Nil(t, response.Rows[unknownIndex].Cost)
	require.Equal(t, "unknown", response.Rows[unknownIndex].CostState)
	require.Nil(t, response.Rows[unknownIndex].DurationMS)
	require.Nil(t, response.Rows[unknownIndex].TTFTMS)
	require.Nil(t, response.Rows[unknownIndex].TPotMS)
	require.Nil(t, response.Rows[unknownIndex].TokensPerSec)
	require.NotNil(t, response.Rows[zeroIndex].Cost)
	require.Zero(t, *response.Rows[zeroIndex].Cost)
	require.Equal(t, "recorded", response.Rows[zeroIndex].CostState)
	require.NotNil(t, response.Rows[zeroIndex].DurationMS)
	require.Zero(t, *response.Rows[zeroIndex].DurationMS)
}
