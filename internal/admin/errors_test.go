package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/fusion-gateway/fusion-gateway/internal/config"
	"github.com/fusion-gateway/fusion-gateway/internal/insights"
	persistpg "github.com/fusion-gateway/fusion-gateway/internal/persist/pg"
)

func newIsolatedAdminInsightsHandler(t *testing.T) (*Handler, *pgxpool.Pool, context.Context) {
	t.Helper()
	dsn := os.Getenv("FUSION_GW_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("isolated PostgreSQL not configured")
	}
	if strings.Contains(dsn, "host=/") && !strings.Contains(dsn, "host=/private/tmp/") && !strings.Contains(dsn, "host=/tmp/") {
		t.Fatal("isolated PostgreSQL must use a loopback or temporary socket DSN")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	admin, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	name := "fusion_admin_insights_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	_, err = admin.Exec(ctx, "CREATE DATABASE "+name)
	require.NoError(t, err)
	poolConfig, err := pgxpool.ParseConfig(dsn)
	require.NoError(t, err)
	poolConfig.ConnConfig.Database = name
	pool, err := pgxpool.NewWithConfig(ctx, poolConfig)
	require.NoError(t, err)
	databaseDSN := fmt.Sprintf("host='%s' port=%d user='%s' password='%s' dbname='%s' sslmode=disable",
		strings.ReplaceAll(poolConfig.ConnConfig.Host, "'", "\\'"), poolConfig.ConnConfig.Port,
		strings.ReplaceAll(poolConfig.ConnConfig.User, "'", "\\'"), strings.ReplaceAll(poolConfig.ConnConfig.Password, "'", "\\'"), name)
	persistenceConfig := config.PersistenceConfig{Postgres: config.PersistencePostgresConfig{
		MaxOpenConns: 4, MaxIdleConns: 1, ConnTimeoutSecs: 5,
	}}
	sink, err := persistpg.New(persistenceConfig, databaseDSN)
	require.NoError(t, err)
	service, err := insights.New(persistenceConfig, databaseDSN)
	require.NoError(t, err)
	t.Cleanup(func() {
		service.Close()
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer closeCancel()
		require.NoError(t, sink.Close(closeCtx))
		pool.Close()
		_, dropErr := admin.Exec(closeCtx, "DROP DATABASE "+name+" WITH (FORCE)")
		require.NoError(t, dropErr)
		admin.Close()
	})
	for _, table := range []string{"fg_request_logs", "fg_request_payloads", "fg_stream_chunks"} {
		_, err = pool.Exec(ctx, fmt.Sprintf(`CREATE TABLE %s_default PARTITION OF %s DEFAULT`, table, table))
		require.NoError(t, err)
	}
	return &Handler{insights: service}, pool, ctx
}

func insightsHandlerRequest(method, path string, body []byte) *http.Request {
	return httptest.NewRequest(method, path, bytes.NewReader(body))
}

func TestInsightsHTTPExportValidationAndUnavailable(t *testing.T) {
	recorder := httptest.NewRecorder()
	(&Handler{}).handleInsightsExport(recorder, insightsHandlerRequest(http.MethodPost, "/admin/api/insights/export", nil))
	require.Equal(t, http.StatusServiceUnavailable, recorder.Code)
	var failure map[string]any
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &failure))
	require.Equal(t, "persistence_unavailable", failure["code"])
	require.NotContains(t, recorder.Body.String(), "dsn")

	recorder = httptest.NewRecorder()
	(&Handler{insights: &insights.Service{}}).handleInsightsExport(recorder, insightsHandlerRequest(http.MethodPost, "/admin/api/insights/export", []byte(`{"investigation":{"window":{"from":"2026-12-01T00:00:00Z","to":"2026-12-01T00:00:00Z"}}}`)))
	require.Equal(t, http.StatusBadRequest, recorder.Code)
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &failure))
	require.Equal(t, "invalid_investigation", failure["code"])
	require.Equal(t, "", recorder.Header().Get("Content-Disposition"))
}

func TestInsightsOverviewUsesSelectedNamedTimezone(t *testing.T) {
	h, _, _ := newIsolatedAdminInsightsHandler(t)
	recorder := httptest.NewRecorder()
	h.handleInsightsOverview(recorder, insightsHandlerRequest(http.MethodGet, "/admin/api/insights/overview?from=2026-03-08T08:00:00Z&to=2026-03-09T07:00:00Z&granularity=day&timezone=America%2FLos_Angeles", nil))
	require.Equal(t, http.StatusOK, recorder.Code)
	var response insights.OverviewResponse
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
	require.Equal(t, "America/Los_Angeles", response.Meta.Investigation.Window.Timezone)
}

func TestInsightsHTTPReadHandlersReturnTypedErrors(t *testing.T) {
	h, _, ctx := newIsolatedAdminInsightsHandler(t)
	requests := []struct {
		name   string
		method string
		path   string
		body   string
		handle http.HandlerFunc
	}{
		{"overview", http.MethodGet, "/admin/api/insights/overview?from=2026-12-01T00:00:00Z&to=2026-12-01T01:00:00Z", "", h.handleInsightsOverview},
		{"errors", http.MethodGet, "/admin/api/insights/errors?from=2026-12-01T00:00:00Z&to=2026-12-01T01:00:00Z", "", h.handleInsightsErrors},
		{"spend", http.MethodGet, "/admin/api/insights/spend?from=2026-12-01T00:00:00Z&to=2026-12-01T01:00:00Z", "", h.handleInsightsSpend},
		{"summary", http.MethodGet, "/admin/api/insights/summary?from=2026-12-01T00:00:00Z&to=2026-12-01T01:00:00Z&group_by=model", "", h.handleInsightsSummary},
		{"rescued", http.MethodGet, "/admin/api/insights/rescued?from=2026-12-01T00:00:00Z&to=2026-12-01T01:00:00Z", "", h.handleInsightsRescued},
		{"compare", http.MethodGet, "/admin/api/insights/compare?from=2026-12-01T00:00:00Z&to=2026-12-01T01:00:00Z", "", h.handleInsightsCompare},
		{"latency", http.MethodGet, "/admin/api/insights/latency?from=2026-12-01T00:00:00Z&to=2026-12-01T01:00:00Z&granularity=hour", "", h.handleInsightsLatency},
		{"timeline", http.MethodGet, "/admin/api/insights/timeline?from=2026-12-01T00:00:00Z&to=2026-12-01T01:00:00Z&granularity=hour", "", h.handleInsightsTimeline},
		{"search", http.MethodPost, "/admin/api/insights/logs/search", `{"from":"2026-12-01T00:00:00Z","to":"2026-12-01T01:00:00Z","population":"generation"}`, h.handleInsightsLogSearch},
		{"anomalies", http.MethodGet, "/admin/api/anomalies?from=2026-12-01T00:00:00Z&to=2026-12-01T01:00:00Z", "", h.handleAnomaliesList},
		{"hardware", http.MethodGet, "/admin/api/insights/hw-samples?from=2026-12-01T00:00:00Z&to=2026-12-01T01:00:00Z", "", h.handleInsightsHWSamples},
		{"slo", http.MethodPost, "/admin/api/insights/slo", `{"window":{"from":"2026-12-01T00:00:00Z","to":"2026-12-01T01:00:00Z"}}`, h.handleInsightsSLO},
		{"chunks", http.MethodGet, "/admin/api/insights/logs/export-test/chunks", "", h.handleInsightsLogPayload},
		{"payload", http.MethodGet, "/admin/api/insights/logs/export-test/payload", "", h.handleInsightsLogPayload},
		{"events", http.MethodGet, "/admin/api/events", "", h.handleInsightsEvents},
		{"spec", http.MethodGet, "/admin/api/insights/spec", "", h.handleInsightsSpecSamples},
	}
	for _, test := range requests {
		t.Run(test.name+" unexpected database error", func(t *testing.T) {
			if test.name == "slo" {
				target := 95.0
				streaming := false
				h.insights.SetSLOConfig(insights.SLOConfig{EndToEnd: &insights.SLOThreshold{TargetMS: 1000, AttainmentPct: &target, Streaming: &streaming}})
			}
			cancelled, cancel := context.WithCancel(ctx)
			cancel()
			request := insightsHandlerRequest(test.method, test.path, []byte(test.body)).WithContext(cancelled)
			recorder := httptest.NewRecorder()
			test.handle(recorder, request)
			require.Equal(t, http.StatusInternalServerError, recorder.Code)
			var failure map[string]any
			require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &failure))
			require.Equal(t, "internal_error", failure["code"])
			require.Equal(t, "insights query failed", failure["message"])
			require.NotContains(t, recorder.Body.String(), "password")
		})
	}
}

func TestInsightsHTTPReadHandlersReturnTimeoutAndNotFound(t *testing.T) {
	h, _, ctx := newIsolatedAdminInsightsHandler(t)
	deadline, cancel := context.WithDeadline(ctx, time.Now().Add(-time.Second))
	defer cancel()
	recorder := httptest.NewRecorder()
	h.handleInsightsOverview(recorder, insightsHandlerRequest(http.MethodGet, "/admin/api/insights/overview?from=2026-12-01T00:00:00Z&to=2026-12-01T01:00:00Z", nil).WithContext(deadline))
	require.Equal(t, http.StatusGatewayTimeout, recorder.Code)
	var failure map[string]any
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &failure))
	require.Equal(t, "query_timeout", failure["code"])
	require.Equal(t, "insights query timed out", failure["message"])

	recorder = httptest.NewRecorder()
	h.handleInsightsLogPayload(recorder, insightsHandlerRequest(http.MethodGet, "/admin/api/insights/logs/00000000-0000-0000-0000-000000000000/payload", nil))
	require.Equal(t, http.StatusNotFound, recorder.Code)
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &failure))
	require.Equal(t, "not_found", failure["code"])
	require.NotContains(t, recorder.Body.String(), "SQL")
}

func TestInsightsHTTPReadHandlersRejectInvalidInvestigation(t *testing.T) {
	h, _, _ := newIsolatedAdminInsightsHandler(t)
	for _, test := range []struct {
		name   string
		handle http.HandlerFunc
		path   string
	}{
		{"overview", h.handleInsightsOverview, "/admin/api/insights/overview?from=bad&to=2026-12-01T01:00:00Z"},
		{"errors", h.handleInsightsErrors, "/admin/api/insights/errors?from=bad&to=2026-12-01T01:00:00Z"},
		{"spend", h.handleInsightsSpend, "/admin/api/insights/spend?from=bad&to=2026-12-01T01:00:00Z"},
		{"summary", h.handleInsightsSummary, "/admin/api/insights/summary?from=bad&to=2026-12-01T01:00:00Z&group_by=model"},
		{"rescued", h.handleInsightsRescued, "/admin/api/insights/rescued?from=bad&to=2026-12-01T01:00:00Z"},
		{"compare", h.handleInsightsCompare, "/admin/api/insights/compare?from=bad&to=2026-12-01T01:00:00Z"},
	} {
		t.Run(test.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			test.handle(recorder, insightsHandlerRequest(http.MethodGet, test.path, nil))
			require.Equal(t, http.StatusBadRequest, recorder.Code)
			var failure map[string]any
			require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &failure))
			require.Equal(t, "invalid_investigation", failure["code"])
			require.NotContains(t, recorder.Body.String(), "cannot parse")
		})
	}
}

func TestInsightsHTTPExportLegacyGETUsesSameEnvelope(t *testing.T) {
	h, _, _ := newIsolatedAdminInsightsHandler(t)
	recorder := httptest.NewRecorder()
	h.handleInsightsExport(recorder, insightsHandlerRequest(http.MethodGet, "/admin/api/insights/export?window_hours=1&limit=1", nil))
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	require.Equal(t, "application/x-ndjson", recorder.Header().Get("Content-Type"))
	var first map[string]any
	decoder := json.NewDecoder(recorder.Body)
	require.NoError(t, decoder.Decode(&first))
	require.Equal(t, "metadata", first["record_type"])
	require.Equal(t, insights.ExportVersion, first["version"])
	require.Contains(t, first["coverage"].(map[string]any)["limitations"], "legacy_window_hours_compatibility")
	var terminal map[string]any
	require.NoError(t, decoder.Decode(&terminal))
	require.Equal(t, "terminal", terminal["record_type"])
	require.Equal(t, "complete", terminal["outcome"])
}
