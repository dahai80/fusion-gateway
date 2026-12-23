package insights

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const (
	ExportVersion      = "fusion.gateway.investigation-export.v1"
	DefaultExportLimit = 10000
	MaxExportLimit     = 100000
)

var (
	ErrInvalidInvestigation   = errors.New("invalid investigation")
	ErrPersistenceUnavailable = errors.New("insights persistence unavailable")
)

type ExportRequest struct {
	Investigation            Investigation        `json:"investigation"`
	Filters                  InvestigationFilters `json:"filters"`
	Limit                    int                  `json:"limit,omitempty"`
	CompatibilityLimitations []string             `json:"-"`
}

type ExportMetadata struct {
	RecordType           string                `json:"record_type"`
	Version              string                `json:"version"`
	GeneratedAt          time.Time             `json:"generated_at"`
	GatewayVersion       string                `json:"gateway_version"`
	GatewayCommit        string                `json:"gateway_commit"`
	AggregationVersion   string                `json:"aggregation_version"`
	Investigation        Investigation         `json:"investigation"`
	SLO                  SLOConfig             `json:"slo"`
	Sources              []SourceStatus        `json:"sources"`
	Coverage             Coverage              `json:"coverage"`
	Metrics              map[string]MetricMeta `json:"metrics"`
	RecordedCost         RecordedCostSummary   `json:"recorded_cost"`
	CurrentPriceEstimate CurrentPriceEstimate  `json:"current_price_estimate"`
	ComparisonMode       string                `json:"comparison_mode"`
	ComparabilityLimits  []string              `json:"comparability_limits,omitempty"`
}

type ExportTerminal struct {
	RecordType  string `json:"record_type"`
	Outcome     string `json:"outcome"`
	RowsWritten int64  `json:"rows_written"`
	Error       string `json:"error,omitempty"`
}

type RowQuery interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

type exportBuildInfo struct {
	Version string
	Commit  string
}

type exportRow struct {
	ID               string    `json:"id"`
	Timestamp        time.Time `json:"ts"`
	RequestID        string    `json:"request_id"`
	TraceID          *string   `json:"trace_id,omitempty"`
	CorrelationID    *string   `json:"correlation_id,omitempty"`
	SessionID        *string   `json:"session_id,omitempty"`
	APIKeyName       *string   `json:"api_key_name,omitempty"`
	ProjectID        *string   `json:"project_id,omitempty"`
	SpaceID          *string   `json:"space_id,omitempty"`
	ChatID           *string   `json:"chat_id,omitempty"`
	Scenario         *string   `json:"scenario,omitempty"`
	Endpoint         string    `json:"endpoint"`
	RequestType      string    `json:"request_type"`
	IsStream         bool      `json:"is_stream"`
	Model            string    `json:"model"`
	ModelMapped      *string   `json:"model_mapped,omitempty"`
	Backend          string    `json:"backend"`
	BackendType      string    `json:"backend_type"`
	RouteReason      *string   `json:"route_reason,omitempty"`
	RouteReceipt     *string   `json:"route_receipt,omitempty"`
	StatusCode       int       `json:"status_code"`
	IsSuccess        bool      `json:"is_success"`
	ErrorMessage     *string   `json:"error_message,omitempty"`
	InputTokens      *int64    `json:"input_tokens"`
	OutputTokens     *int64    `json:"output_tokens"`
	TotalTokens      *int64    `json:"total_tokens"`
	CachedTokens     *int64    `json:"cached_tokens"`
	Cost             *float64  `json:"cost"`
	CostUSD          *float64  `json:"cost_usd"`
	LocalSavings     *float64  `json:"local_savings"`
	DurationMS       *float64  `json:"duration_ms"`
	TTFTMS           *float64  `json:"ttft_ms"`
	TPOTMS           *float64  `json:"tpot_ms"`
	TPOTP95MS        *float64  `json:"tpot_p95_ms"`
	ChunkCount       *int64    `json:"chunk_count"`
	TokensPerSec     *float64  `json:"tokens_per_sec"`
	ContainsPII      bool      `json:"contains_pii"`
	PromptSHA256     *string   `json:"prompt_sha256,omitempty"`
	PromptLenBucket  *string   `json:"prompt_len_bucket,omitempty"`
	MaxTokens        *int64    `json:"max_tokens"`
	Temperature      *float64  `json:"temperature"`
	ToolsCount       *int64    `json:"tools_count"`
	PrefixOverlap    *float64  `json:"prefix_overlap"`
	Role             *string   `json:"role,omitempty"`
	RolePrimary      *string   `json:"role_primary,omitempty"`
	FinalModel       *string   `json:"final_model,omitempty"`
	FallbackUsed     bool      `json:"fallback_used"`
	ReplayOriginalID *string   `json:"replay_original_request_id,omitempty"`
	ReplayID         *string   `json:"replay_id,omitempty"`
}

const exportSelectColumns = `
	id::text, ts, request_id, trace_id, correlation_id, session_id, api_key_name,
	project_id, space_id, chat_id, scenario, endpoint, request_type, is_stream,
	model, model_mapped, backend, backend_type, route_reason, route_receipt,
	status_code, is_success, error_message, input_tokens, output_tokens,
	total_tokens, cached_tokens, cost, cost_usd, local_savings, duration_ms,
	ttft_ms, tpot_ms, tpot_p95_ms, chunk_count, tokens_per_sec, contains_pii,
	prompt_sha256, prompt_len_bucket, max_tokens, temperature, tools_count,
	prefix_overlap, role, role_primary, final_model, fallback_used,
	replay_original_request_id, replay_id`

func normalizeExportRequest(req ExportRequest, defaultLimit int) (ExportRequest, time.Time, time.Time, error) {
	investigation, err := ParseInvestigation(req.Investigation, time.Now())
	if err != nil {
		return req, time.Time{}, time.Time{}, fmt.Errorf("%w: %v", ErrInvalidInvestigation, err)
	}
	for name, value := range map[string]string{
		"project_id": req.Filters.ProjectID, "backend": req.Filters.Backend,
		"backend_type": req.Filters.BackendType, "model": req.Filters.Model,
		"endpoint": req.Filters.Endpoint, "scenario": req.Filters.Scenario,
	} {
		if value != "" {
			return req, time.Time{}, time.Time{}, fmt.Errorf("%w: filter %s must be inside investigation.filters", ErrInvalidInvestigation, name)
		}
	}
	if req.Filters.IsStream != nil || req.Filters.IsSuccess != nil {
		return req, time.Time{}, time.Time{}, fmt.Errorf("%w: boolean filters must be inside investigation.filters", ErrInvalidInvestigation)
	}
	if defaultLimit <= 0 {
		defaultLimit = DefaultExportLimit
	}
	if req.Limit == 0 {
		req.Limit = defaultLimit
	}
	if req.Limit < 0 || req.Limit > MaxExportLimit {
		return req, time.Time{}, time.Time{}, fmt.Errorf("%w: limit must be between 1 and %d", ErrInvalidInvestigation, MaxExportLimit)
	}
	req.Investigation = investigation
	from, _ := time.Parse(time.RFC3339, investigation.Window.From)
	to, _ := time.Parse(time.RFC3339, investigation.Window.To)
	return req, from, to, nil
}

func ExportInvestigation(ctx context.Context, db RowQuery, w io.Writer, req ExportRequest, supplied ExportMetadata, limit int) error {
	req, from, to, err := normalizeExportRequest(req, limit)
	if err != nil {
		return err
	}
	if db == nil {
		return ErrPersistenceUnavailable
	}
	filter, filterArgs, err := filterSQL(req.Investigation)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidInvestigation, err)
	}
	args := []any{from, to}
	args = append(args, filterArgs...)
	base := " FROM fg_request_logs WHERE ts >= $1 AND ts < $2" + renumberFilterPlaceholders(filter, 2)
	var total int64
	var earliest, latest *time.Time
	if err := db.QueryRow(ctx, "SELECT count(*), min(ts), max(ts)"+base, args...).Scan(&total, &earliest, &latest); err != nil {
		return fmt.Errorf("export coverage query: %w", err)
	}
	rows, err := db.Query(ctx, "SELECT "+exportSelectColumns+base+" ORDER BY ts ASC, id ASC LIMIT $"+strconv.Itoa(len(args)+1), append(args, req.Limit+1)...)
	if err != nil {
		return fmt.Errorf("export row query: %w", err)
	}
	defer rows.Close()
	if req.Limit < int(total) {
		supplied.Coverage.Truncated = true
		supplied.Coverage.Limitations = append(supplied.Coverage.Limitations, "row_cap_oldest_matching_rows")
	}
	// ReturnedRows here is the planned row count before streaming starts; the
	// terminal record's RowsWritten is the only confirmed count. Scan or write
	// failures mid-stream make the terminal the authoritative number, so the
	// metadata carries a limitation saying exactly that.
	supplied.Coverage.ReturnedRows = min(int64(req.Limit), total)
	supplied.Coverage.TotalRows = &total
	supplied.Coverage.EarliestSampleAt = earliest
	supplied.Coverage.LatestSampleAt = latest
	supplied.Coverage.LatestPersistedAt = latest
	supplied.RecordType = "metadata"
	supplied.Version = ExportVersion
	// Aggregation version is a server-side fact: honor the server caller's
	// supplied metadata, but never inherit it from the client request — the
	// old empty-fallback to req.Investigation.AggregationVersion let a caller
	// stamp a false reproducibility version into authoritative exports.
	if supplied.AggregationVersion == "" {
		supplied.AggregationVersion = "v1"
	}
	if supplied.GeneratedAt.IsZero() {
		supplied.GeneratedAt = time.Now().UTC()
	}
	supplied.Investigation = req.Investigation
	if supplied.Sources == nil {
		supplied.Sources = sourceStatuses(total)
	}
	if supplied.Metrics == nil {
		supplied.Metrics = map[string]MetricMeta{}
	}
	if supplied.ComparisonMode == "" {
		supplied.ComparisonMode = "observational"
	}
	if supplied.ComparabilityLimits == nil {
		supplied.ComparabilityLimits = []string{"not_a_controlled_experiment", "correlation_does_not_imply_causation"}
	}
	supplied.Coverage.Limitations = append(supplied.Coverage.Limitations, "request_payloads_excluded", "credentials_excluded", "metadata_returned_rows_is_expected_count_terminal_rows_written_is_actual")
	supplied.Coverage.Limitations = append(supplied.Coverage.Limitations, req.CompatibilityLimitations...)
	encoder := json.NewEncoder(w)
	if err := encoder.Encode(supplied); err != nil {
		return fmt.Errorf("write export metadata: %w", err)
	}
	var returned int64
	for rows.Next() && returned < int64(req.Limit) {
		var row exportRow
		if err := rows.Scan(
			&row.ID, &row.Timestamp, &row.RequestID, &row.TraceID, &row.CorrelationID,
			&row.SessionID, &row.APIKeyName, &row.ProjectID, &row.SpaceID, &row.ChatID,
			&row.Scenario, &row.Endpoint, &row.RequestType, &row.IsStream, &row.Model,
			&row.ModelMapped, &row.Backend, &row.BackendType, &row.RouteReason,
			&row.RouteReceipt, &row.StatusCode, &row.IsSuccess, &row.ErrorMessage,
			&row.InputTokens, &row.OutputTokens, &row.TotalTokens, &row.CachedTokens,
			&row.Cost, &row.CostUSD, &row.LocalSavings, &row.DurationMS, &row.TTFTMS,
			&row.TPOTMS, &row.TPOTP95MS, &row.ChunkCount, &row.TokensPerSec,
			&row.ContainsPII, &row.PromptSHA256, &row.PromptLenBucket, &row.MaxTokens,
			&row.Temperature, &row.ToolsCount, &row.PrefixOverlap, &row.Role,
			&row.RolePrimary, &row.FinalModel, &row.FallbackUsed, &row.ReplayOriginalID,
			&row.ReplayID,
		); err != nil {
			terminalErr := writeExportTerminal(encoder, "failed", returned, err)
			return errors.Join(fmt.Errorf("scan export row: %w", err), terminalErr)
		}
		if err := encoder.Encode(struct {
			RecordType string    `json:"record_type"`
			Row        exportRow `json:"row"`
		}{RecordType: "row", Row: row}); err != nil {
			return fmt.Errorf("write export row: %w", err)
		}
		returned++
	}
	if err := rows.Err(); err != nil {
		terminalErr := writeExportTerminal(encoder, "failed", returned, err)
		return errors.Join(fmt.Errorf("export rows: %w", err), terminalErr)
	}
	slog.Info("investigation export streamed", "rows", returned, "total", total, "limit", req.Limit)
	return writeExportTerminal(encoder, "complete", returned, nil)
}

// renumberFilterPlaceholders shifts every $N placeholder by offset in a single
// left-to-right pass. The previous highest-first strings.ReplaceAll loop
// corrupted two-digit results: $8 -> $10, then the $1 pass turned $10 into $30
// (and $9 -> $11 -> $31). The regex pass never re-scans its own output, so
// $8 -> $10 and $9 -> $11 survive intact.
func renumberFilterPlaceholders(filter string, offset int) string {
	return filterPlaceholderRe.ReplaceAllStringFunc(filter, func(match string) string {
		number, err := strconv.Atoi(match[1:])
		if err != nil {
			return match
		}
		return "$" + strconv.Itoa(number+offset)
	})
}

var filterPlaceholderRe = regexp.MustCompile(`\$\d+`)

func writeExportTerminal(encoder *json.Encoder, outcome string, rows int64, streamErr error) error {
	record := ExportTerminal{RecordType: "terminal", Outcome: outcome, RowsWritten: rows}
	if streamErr != nil {
		slog.Error("investigation export stream failed", "rows", rows, "error", streamErr)
		record.Error = "export stream failed; file is incomplete"
	}
	if err := encoder.Encode(record); err != nil {
		return fmt.Errorf("write export terminal: %w", err)
	}
	return nil
}

func (s *Service) SetBuildInfo(version, commit string) {
	if version == "" {
		version = "dev"
	}
	if commit == "" {
		commit = "unknown"
	}
	s.buildInfo.Store(&exportBuildInfo{Version: version, Commit: commit})
}

func (s *Service) ExportInvestigation(ctx context.Context, w io.Writer, req ExportRequest) error {
	req, from, to, err := normalizeExportRequest(req, DefaultExportLimit)
	if err != nil {
		return err
	}
	if s == nil || s.pool == nil {
		return ErrPersistenceUnavailable
	}
	filter, filterArgs, err := filterSQL(req.Investigation)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidInvestigation, err)
	}
	base := " FROM fg_request_logs WHERE ts >= $1 AND ts < $2" + renumberFilterPlaceholders(filter, 2)
	args := append([]any{from, to}, filterArgs...)
	costRows, err := s.pool.Query(ctx, `SELECT cost, model, input_tokens, output_tokens`+base, args...)
	if err != nil {
		return fmt.Errorf("export cost coverage query: %w", err)
	}
	recorded := newRecordedCostSummary()
	pricingTable := s.pricingTable()
	estimate := newCurrentPriceEstimate(pricingTable)
	for costRows.Next() {
		var cost *float64
		var model string
		var input, output *int64
		if err := costRows.Scan(&cost, &model, &input, &output); err != nil {
			costRows.Close()
			return fmt.Errorf("export cost coverage scan: %w", err)
		}
		if cost == nil {
			recorded.add(nil, 0, 1)
		} else {
			recorded.add(cost, 1, 0)
		}
		estimate.add(pricingTable, model, input, output, 1)
	}
	if err := costRows.Err(); err != nil {
		costRows.Close()
		return fmt.Errorf("export cost coverage rows: %w", err)
	}
	costRows.Close()
	metadata := ExportMetadata{
		GatewayVersion: "dev", GatewayCommit: "unknown",
		AggregationVersion: "v1",
		RecordedCost:       recorded, CurrentPriceEstimate: estimate,
		ComparisonMode:      "observational",
		ComparabilityLimits: []string{"not_a_controlled_experiment", "correlation_does_not_imply_causation"},
	}
	if info := s.buildInfo.Load(); info != nil {
		metadata.GatewayVersion = info.Version
		metadata.GatewayCommit = info.Commit
	}
	if cfg := s.sloConfig.Load(); cfg != nil {
		metadata.SLO = *cloneSLOConfig(*cfg)
	}
	if snapshot, available := s.SnapshotPersistence(); available {
		metadata.Coverage.PersistenceEnqueued = &snapshot.Enqueued
		metadata.Coverage.PersistenceWritten = &snapshot.Written
		metadata.Coverage.PersistenceDropped = &snapshot.Dropped
		metadata.Coverage.Limitations = append(metadata.Coverage.Limitations, "process_lifetime_not_historical_window_coverage")
	}
	return ExportInvestigation(ctx, s.pool, &exportStreamWriter{writer: w}, req, metadata, DefaultExportLimit)
}

type exportStreamWriter struct {
	writer io.Writer
}

func (w *exportStreamWriter) Write(data []byte) (int, error) {
	if response, ok := w.writer.(http.ResponseWriter); ok {
		response.Header().Set("Content-Type", "application/x-ndjson")
		response.Header().Set("Content-Disposition", `attachment; filename="fusion-investigation-export.ndjson"`)
	}
	return w.writer.Write(data)
}

type InsightsHTTPError struct {
	Status  int    `json:"-"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *InsightsHTTPError) Error() string { return e.Message }

func insightsErrorStatus(err error) (int, string, string) {
	var typed *InsightsHTTPError
	if errors.As(err, &typed) {
		return typed.Status, typed.Code, typed.Message
	}
	switch {
	case errors.Is(err, ErrInvalidInvestigation):
		return http.StatusBadRequest, "invalid_investigation", "invalid investigation parameters"
	case errors.Is(err, pgx.ErrNoRows):
		return http.StatusNotFound, "not_found", "requested record not found"
	case errors.Is(err, ErrPersistenceUnavailable):
		return http.StatusServiceUnavailable, "persistence_unavailable", "insights persistence unavailable"
	case errors.Is(err, context.DeadlineExceeded):
		return http.StatusGatewayTimeout, "query_timeout", "insights query timed out"
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "57014" {
		return http.StatusGatewayTimeout, "query_timeout", "insights query timed out"
	}
	return http.StatusInternalServerError, "internal_error", "insights query failed"
}

func WriteInsightsError(w http.ResponseWriter, err error) {
	if err == nil {
		return
	}
	status, code, message := insightsErrorStatus(err)
	slog.Warn("insights request failed", "status", status, "code", code, "error", err)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(InsightsHTTPError{Code: code, Message: message})
}
