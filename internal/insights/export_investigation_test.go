package insights

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

func decodeInvestigationExport(t *testing.T, raw []byte) []map[string]any {
	t.Helper()
	var records []map[string]any
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	for scanner.Scan() {
		var record map[string]any
		require.NoError(t, json.Unmarshal(scanner.Bytes(), &record))
		records = append(records, record)
	}
	require.NoError(t, scanner.Err())
	return records
}

func validExportRequest() ExportRequest {
	return ExportRequest{Investigation: Investigation{
		Window: InvestigationWindow{
			From: "2026-12-01T00:00:00Z", To: "2026-12-01T01:00:00Z",
			Timezone: "UTC", Granularity: "hour",
		},
		Population: PopulationGeneration,
		Filters:    InvestigationFilters{Backend: "local-a", Model: "qwen"},
	}}
}

func TestExportInvestigationValidationPrecedesDatabase(t *testing.T) {
	request := validExportRequest()
	request.Limit = 100001
	var output bytes.Buffer
	err := ExportInvestigation(context.Background(), nil, &output, request, ExportMetadata{}, 10000)
	require.ErrorContains(t, err, "limit")
	require.Empty(t, output.Bytes())
}

func TestExportInvestigationPreservesNullsOrderAndTruncation(t *testing.T) {
	ctx, pool, _ := newIsolatedInsightsDB(t)
	rows := []struct {
		id, requestID, timestamp string
		cost                     any
		duration                 any
	}{
		{"00000000-0000-0000-0000-000000000002", "export-b", "2026-12-01T00:20:00Z", nil, 0},
		{"00000000-0000-0000-0000-000000000001", "export-a", "2026-12-01T00:10:00Z", 1.25, nil},
		{"00000000-0000-0000-0000-000000000003", "export-other", "2026-12-01T00:30:00Z", 3.5, 5},
	}
	for _, row := range rows {
		backend := "local-a"
		if row.id == "00000000-0000-0000-0000-000000000003" {
			backend = "other"
		}
		_, err := pool.Exec(ctx, `INSERT INTO fg_request_logs (
			ts,id,request_id,endpoint,request_type,model,backend,backend_type,status_code,is_success,is_stream,cost,duration_ms
		) VALUES ($1,$2,$3,'/v1/chat/completions','chat','qwen',$4,'local',200,true,false,$5,$6)`,
			row.timestamp, row.id, row.requestID, backend, row.cost, row.duration)
		require.NoError(t, err)
	}
	var output bytes.Buffer
	request := validExportRequest()
	request.Limit = 1
	generatedAt := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	err := ExportInvestigation(ctx, pool, &output, request, ExportMetadata{
		GatewayVersion: "v-test", GatewayCommit: "commit-test", GeneratedAt: generatedAt,
		CurrentPriceEstimate: CurrentPriceEstimate{PricingSnapshot: "price-test"},
	}, 10000)
	require.NoError(t, err)
	records := decodeInvestigationExport(t, output.Bytes())
	require.Len(t, records, 3)
	require.Equal(t, "metadata", records[0]["record_type"])
	require.Equal(t, ExportVersion, records[0]["version"])
	metadata := records[0]
	require.Equal(t, "v-test", metadata["gateway_version"])
	require.Equal(t, "commit-test", metadata["gateway_commit"])
	require.Equal(t, "price-test", metadata["current_price_estimate"].(map[string]any)["pricing_snapshot"])
	coverage := metadata["coverage"].(map[string]any)
	require.Equal(t, float64(2), coverage["total_rows"])
	require.Equal(t, true, coverage["truncated"])
	require.Equal(t, "row", records[1]["record_type"])
	exportedRow := records[1]["row"].(map[string]any)
	require.Equal(t, "export-a", exportedRow["request_id"])
	require.Equal(t, 1.25, exportedRow["cost"])
	require.Nil(t, exportedRow["duration_ms"])
	require.Equal(t, "terminal", records[2]["record_type"])
	require.Equal(t, "complete", records[2]["outcome"])
	require.Contains(t, records[0]["coverage"].(map[string]any)["limitations"], "row_cap_oldest_matching_rows")
	require.Equal(t, float64(1), records[2]["rows_written"])
}

type failingExportRows struct {
	pgx.Rows
	next bool
}

func (rows *failingExportRows) Next() bool {
	if rows.next {
		return false
	}
	rows.next = true
	return true
}

func (rows *failingExportRows) Scan(dest ...any) error {
	*dest[0].(*string) = "00000000-0000-0000-0000-000000000001"
	*dest[1].(*time.Time) = time.Now()
	return nil
}

func (rows *failingExportRows) Close() {}

func (rows *failingExportRows) Err() error { return errors.New("stream failed after rows") }

type failingExportDB struct {
	coverageCalls int
	rowCalls      int
}

func (db *failingExportDB) QueryRow(_ context.Context, _ string, _ ...any) pgx.Row {
	db.coverageCalls++
	return errorExportRow{err: nil}
}

func (db *failingExportDB) Query(_ context.Context, _ string, _ ...any) (pgx.Rows, error) {
	db.rowCalls++
	return &failingExportRows{}, nil
}

type errorExportRow struct{ err error }

func (row errorExportRow) Scan(dest ...any) error {
	*dest[0].(*int64) = 1
	return nil
}

type rejectingExportWriter struct {
	records int
}

func (w *rejectingExportWriter) Write(data []byte) (int, error) {
	w.records++
	if w.records == 2 {
		return 0, io.ErrClosedPipe
	}
	return len(data), nil
}

type countingExportDB struct{ rows pgx.Rows }

func (db *countingExportDB) QueryRow(_ context.Context, _ string, _ ...any) pgx.Row {
	return errorExportRow{}
}

func (db *countingExportDB) Query(_ context.Context, _ string, _ ...any) (pgx.Rows, error) {
	return db.rows, nil
}

func TestExportInvestigationWritesTerminalFailure(t *testing.T) {
	db := &failingExportDB{}
	var output bytes.Buffer
	err := ExportInvestigation(context.Background(), db, &output, validExportRequest(), ExportMetadata{}, 10000)
	require.ErrorContains(t, err, "stream failed")
	records := decodeInvestigationExport(t, output.Bytes())
	require.Equal(t, "terminal", records[len(records)-1]["record_type"])
	require.Equal(t, "failed", records[len(records)-1]["outcome"])
	require.Equal(t, 1, db.coverageCalls)
	require.Equal(t, 1, db.rowCalls)
}

func TestExportInvestigationTerminalFailureIsSafe(t *testing.T) {
	db := &countingExportDB{rows: &failingExportRows{}}
	var output bytes.Buffer
	err := ExportInvestigation(context.Background(), db, &output, validExportRequest(), ExportMetadata{}, 10000)
	require.ErrorContains(t, err, "stream failed after rows")
	records := decodeInvestigationExport(t, output.Bytes())
	require.Len(t, records, 3)
	terminal := records[2]
	require.Equal(t, "failed", terminal["outcome"])
	require.Equal(t, float64(1), terminal["rows_written"])
	require.Equal(t, "export stream failed; file is incomplete", terminal["error"])
	require.NotContains(t, output.String(), "stream failed after rows")
}

type scanErrorExportRows struct {
	pgx.Rows
	next  bool
	scans int
}

func (rows *scanErrorExportRows) Next() bool {
	if rows.scans >= 2 {
		return false
	}
	rows.next = true
	return true
}
func (rows *scanErrorExportRows) Close() {}
func (rows *scanErrorExportRows) Scan(dest ...any) error {
	rows.scans++
	if rows.scans == 1 {
		*dest[0].(*string) = "00000000-0000-0000-0000-000000000001"
		*dest[1].(*time.Time) = time.Now()
		return nil
	}
	return errors.New("password=secret scan failed")
}
func (rows *scanErrorExportRows) Err() error { return nil }

func TestExportInvestigationScanFailureAfterOneRow(t *testing.T) {
	db := &countingExportDB{rows: &scanErrorExportRows{}}
	var output bytes.Buffer
	err := ExportInvestigation(context.Background(), db, &output, validExportRequest(), ExportMetadata{}, 10000)
	require.ErrorContains(t, err, "password=secret")
	records := decodeInvestigationExport(t, output.Bytes())
	require.Len(t, records, 3)
	require.Equal(t, "row", records[1]["record_type"])
	require.Equal(t, "failed", records[2]["outcome"])
	require.Equal(t, float64(1), records[2]["rows_written"])
	require.Equal(t, "export stream failed; file is incomplete", records[2]["error"])
	require.NotContains(t, output.String(), "password=secret")
}

func TestExportInvestigationAlwaysClosesRows(t *testing.T) {
	closed := false
	db := &countingExportDB{rows: &closeTrackingExportRows{closed: &closed}}
	var output rejectingExportWriter
	err := ExportInvestigation(context.Background(), db, &output, validExportRequest(), ExportMetadata{}, 10000)
	require.ErrorIs(t, err, io.ErrClosedPipe)
	require.True(t, closed)
}

type closeTrackingExportRows struct {
	pgx.Rows
	closed *bool
	next   bool
}

func (rows *closeTrackingExportRows) Close() { *rows.closed = true }
func (rows *closeTrackingExportRows) Next() bool {
	if rows.next {
		return false
	}
	rows.next = true
	return true
}
func (rows *closeTrackingExportRows) Scan(dest ...any) error {
	*dest[0].(*string) = "00000000-0000-0000-0000-000000000001"
	*dest[1].(*time.Time) = time.Now()
	return nil
}
func (rows *closeTrackingExportRows) Err() error { return nil }

func TestInsightsHTTPErrorMapping(t *testing.T) {
	cancelled, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	<-cancelled.Done()
	cases := []struct {
		err    error
		status int
	}{
		{ErrInvalidInvestigation, http.StatusBadRequest},
		{pgx.ErrNoRows, http.StatusNotFound},
		{ErrPersistenceUnavailable, http.StatusServiceUnavailable},
		{&pgconn.PgError{Code: "57014"}, http.StatusGatewayTimeout},
		{cancelled.Err(), http.StatusGatewayTimeout},
		{errors.New("connection refused"), http.StatusInternalServerError},
	}
	for _, test := range cases {
		recorder := httptest.NewRecorder()
		WriteInsightsError(recorder, test.err)
		require.Equal(t, test.status, recorder.Code)
	}
}

func TestExportInvestigationPostgres(t *testing.T) {
	ctx, pool, _ := newIsolatedInsightsDB(t)
	service := &Service{pool: pool}
	service.SetBuildInfo("export-build", "export-commit")
	target := 95.0
	streaming := false
	service.SetSLOConfig(SLOConfig{EndToEnd: &SLOThreshold{TargetMS: 1000, AttainmentPct: &target, Streaming: &streaming}})
	rows := []struct {
		id        string
		requestID string
		cost      any
		duration  any
		ttft      any
	}{
		{"00000000-0000-0000-0000-000000000011", "export-zero", 0, 0, 0},
		{"00000000-0000-0000-0000-000000000012", "export-null", nil, nil, nil},
	}
	for _, row := range rows {
		_, err := pool.Exec(ctx, `INSERT INTO fg_request_logs (
			ts,id,request_id,endpoint,request_type,model,backend,backend_type,status_code,is_success,is_stream,cost,duration_ms,ttft_ms
		) VALUES ($1,$2,$3,'/v1/chat/completions','chat','qwen','local-a','local',200,true,false,$4,$5,$6)`,
			"2026-12-01T00:10:00Z", row.id, row.requestID, row.cost, row.duration, row.ttft)
		require.NoError(t, err)
	}
	for _, test := range []struct {
		name      string
		limit     int
		truncated bool
		rows      int
	}{
		{"complete", 10, false, 2},
		{"truncated", 1, true, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			var output bytes.Buffer
			request := validExportRequest()
			request.Limit = test.limit
			require.NoError(t, service.ExportInvestigation(ctx, &output, request))
			records := decodeInvestigationExport(t, output.Bytes())
			require.Len(t, records, test.rows+2)
			metadata := records[0]
			require.Equal(t, "export-build", metadata["gateway_version"])
			require.Equal(t, "export-commit", metadata["gateway_commit"])
			require.Equal(t, float64(1000), metadata["slo"].(map[string]any)["end_to_end"].(map[string]any)["target_ms"])
			require.Equal(t, "current", metadata["sources"].([]any)[0].(map[string]any)["status"])
			require.Equal(t, test.truncated, metadata["coverage"].(map[string]any)["truncated"])
			require.Equal(t, "observational", metadata["comparison_mode"])
			if test.rows == 2 {
				zero := records[1]["row"].(map[string]any)
				require.Equal(t, "export-zero", zero["request_id"])
				require.Equal(t, float64(0), zero["cost"])
				require.Equal(t, float64(0), zero["duration_ms"])
				require.Equal(t, float64(0), zero["ttft_ms"])
				null := records[2]["row"].(map[string]any)
				require.Equal(t, "export-null", null["request_id"])
				require.Nil(t, null["cost"])
				require.Nil(t, null["duration_ms"])
				require.Nil(t, null["ttft_ms"])
				require.Equal(t, float64(0), metadata["recorded_cost"].(map[string]any)["total"])
			}
		})
	}
}

type scriptedExportDB struct {
	coverageSQL  string
	coverageArgs []any
	rowSQL       string
	rowArgs      []any
	queryErr     error
}

func (db *scriptedExportDB) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	db.coverageSQL = sql
	db.coverageArgs = args
	return errorExportRow{}
}

func (db *scriptedExportDB) Query(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
	db.rowSQL = sql
	db.rowArgs = args
	if db.queryErr != nil {
		return nil, db.queryErr
	}
	return &failingExportRows{}, nil
}

func TestExportInvestigationUsesAbsoluteBoundsOrderAndCap(t *testing.T) {
	db := &scriptedExportDB{}
	var output bytes.Buffer
	request := validExportRequest()
	request.Investigation.Filters = InvestigationFilters{
		ProjectID: "project-a", Backend: "local-a", BackendType: "local",
		Model: "qwen", Endpoint: "/v1/chat/completions", Scenario: "production",
	}
	request.Limit = 2
	metadata := ExportMetadata{
		AggregationVersion: "aggregation-test",
		ComparisonMode:     "controlled",
		ComparabilityLimits: []string{
			"supplied_experiment_protocol",
		},
	}
	require.Error(t, ExportInvestigation(context.Background(), db, &output, request, metadata, 10000))
	require.Equal(t, []any{time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 1, 1, 0, 0, 0, time.UTC), "project-a", "local-a", "local", "qwen", "/v1/chat/completions", "production"}, db.coverageArgs)
	require.Contains(t, db.coverageSQL, "ts >= $1 AND ts < $2")
	require.Contains(t, db.coverageSQL, "project_id = $3")
	require.Contains(t, db.coverageSQL, "scenario = $8")
	require.Equal(t, append(db.coverageArgs, 3), db.rowArgs)
	require.Contains(t, db.rowSQL, "ORDER BY ts ASC, id ASC LIMIT $9")
	records := decodeInvestigationExport(t, output.Bytes())
	require.Equal(t, "aggregation-test", records[0]["aggregation_version"])
	require.Equal(t, "controlled", records[0]["comparison_mode"])
	require.Equal(t, []any{"supplied_experiment_protocol"}, records[0]["comparability_limits"])
	require.NotContains(t, output.String(), "request_body")
	require.NotContains(t, output.String(), "response_body")
}

func TestExportInvestigationPreflightQueryFailureDoesNotCommit(t *testing.T) {
	db := &scriptedExportDB{queryErr: errors.New("password=secret query failed")}
	var output bytes.Buffer
	err := ExportInvestigation(context.Background(), db, &output, validExportRequest(), ExportMetadata{}, 10000)
	require.ErrorContains(t, err, "password=secret")
	require.Empty(t, output.Bytes())
}

type cancelledExportRows struct{ failingExportRows }

func (rows *cancelledExportRows) Err() error { return context.Canceled }

func TestExportInvestigationContextCancellationWritesFailedTerminal(t *testing.T) {
	db := &countingExportDB{rows: &cancelledExportRows{}}
	var output bytes.Buffer
	err := ExportInvestigation(context.Background(), db, &output, validExportRequest(), ExportMetadata{}, 10000)
	require.ErrorIs(t, err, context.Canceled)
	records := decodeInvestigationExport(t, output.Bytes())
	require.Len(t, records, 3)
	require.Equal(t, "failed", records[2]["outcome"])
	require.Equal(t, float64(1), records[2]["rows_written"])
}

func TestExportInvestigationEmptySource(t *testing.T) {
	ctx, pool, _ := newIsolatedInsightsDB(t)
	var output bytes.Buffer
	require.NoError(t, ExportInvestigation(ctx, pool, &output, validExportRequest(), ExportMetadata{}, 10000))
	records := decodeInvestigationExport(t, output.Bytes())
	require.Len(t, records, 2)
	sources := records[0]["sources"].([]any)
	require.Len(t, sources, 1)
	require.Equal(t, "empty", sources[0].(map[string]any)["status"])
	require.Equal(t, float64(0), records[1]["rows_written"])
}

var _ RowQuery = (*pgxpool.Pool)(nil)
