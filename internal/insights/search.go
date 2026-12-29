package insights

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"
)

// SearchQuery is the Explorer request DSL (plan §8, POST — too many filters
// for query params). All fields optional except the enforced time window.
type SearchQuery struct {
	From                    string     `json:"from"`
	To                      string     `json:"to"`
	Timezone                string     `json:"timezone,omitempty"`
	Granularity             string     `json:"granularity,omitempty"`
	Population              Population `json:"population,omitempty"`
	Q                       string     `json:"q,omitempty"`
	RequestID               string     `json:"request_id,omitempty"`
	TraceID                 string     `json:"trace_id,omitempty"`
	CorrelationID           string     `json:"correlation_id,omitempty"`
	SessionID               string     `json:"session_id,omitempty"`
	Endpoint                string     `json:"endpoint,omitempty"`
	RouteReason             string     `json:"route_reason,omitempty"`
	FallbackUsed            *bool      `json:"fallback_used,omitempty"`
	Backend                 string     `json:"backend,omitempty"`
	BackendType             string     `json:"backend_type,omitempty"`
	Model                   string     `json:"model,omitempty"`
	FinalModel              string     `json:"final_model,omitempty"`
	ProjectID               string     `json:"project_id,omitempty"`
	APIKeyName              string     `json:"api_key_name,omitempty"`
	Scenario                string     `json:"scenario,omitempty"`
	Role                    string     `json:"role,omitempty"`
	StatusCode              int        `json:"status_code,omitempty"`
	IsStream                *bool      `json:"is_stream,omitempty"`
	IsSuccess               *bool      `json:"is_success,omitempty"`
	MinDurationMS           float64    `json:"min_duration_ms,omitempty"`
	Limit                   int        `json:"limit,omitempty"`
	Offset                  int        `json:"offset,omitempty"`
}

// SearchRow is one log row WITHOUT payload columns (plan §8 guard: list
// queries never touch fg_request_payloads).
type SearchRow struct {
	ID                      string   `json:"id"`
	TS                      string   `json:"ts"`
	RequestID               string   `json:"request_id"`
	APIKeyName              string   `json:"api_key_name,omitempty"`
	ProjectID               string   `json:"project_id,omitempty"`
	Endpoint                string   `json:"endpoint"`
	IsStream                bool     `json:"is_stream"`
	Model                   string   `json:"model"`
	ModelMapped             string   `json:"model_mapped,omitempty"`
	Backend                 string   `json:"backend"`
	BackendType             string   `json:"backend_type"`
	RouteReason             string   `json:"route_reason,omitempty"`
	RouteReceipt            string   `json:"route_receipt,omitempty"`
	TraceID                 string   `json:"trace_id,omitempty"`
	CorrelationID           string   `json:"correlation_id,omitempty"`
	SessionID               string   `json:"session_id,omitempty"`
	FinalModel              string   `json:"final_model,omitempty"`
	FallbackUsed            bool     `json:"fallback_used"`
	Role                    string   `json:"role,omitempty"`
	Scenario                string   `json:"scenario,omitempty"`
	StatusCode              int      `json:"status_code"`
	IsSuccess               bool     `json:"is_success"`
	ErrorMessage            string   `json:"error_message,omitempty"`
	InputTokens             int      `json:"input_tokens"`
	OutputTokens            int      `json:"output_tokens"`
	TotalTokens             int      `json:"total_tokens"`
	Cost                    *float64 `json:"cost"`
	CostState               string   `json:"cost_state"`
	DurationMS              *float64 `json:"duration_ms"`
	TTFTMS                  *float64 `json:"ttft_ms"`
	TPotMS                  *float64 `json:"tpot_ms"`
	ChunkCount              int      `json:"chunk_count"`
	TokensPerSec            *float64 `json:"tokens_per_sec"`
	ClientIP                string   `json:"client_ip,omitempty"`
	UserAgent               string   `json:"user_agent,omitempty"`
	ContainsPII             bool     `json:"contains_pii"`
	ReplayOriginalRequestID string   `json:"replay_original_request_id,omitempty"`
	ReplayRequestID         string   `json:"replay_request_id,omitempty"`
	ReplayLinkStatus        string   `json:"replay_link_status"`
}

// SearchResponse is the Explorer list + total for pagination.
type SearchResponse struct {
	From   string      `json:"from"`
	To     string      `json:"to"`
	Total  int64       `json:"total"`
	Limit  int         `json:"limit"`
	Offset int         `json:"offset"`
	Rows   []SearchRow `json:"rows"`
}

func (s *Service) Search(ctx context.Context, sq SearchQuery) (*SearchResponse, error) {
	from, to, err := windowBounds(sq.From, sq.To)
	if err != nil {
		return nil, err
	}
	if sq.Limit <= 0 || sq.Limit > 200 {
		sq.Limit = 50
	}
	if sq.Offset < 0 {
		sq.Offset = 0
	}
	investigation := Investigation{
		Population: sq.Population,
		Filters: InvestigationFilters{
			ProjectID: sq.ProjectID, Backend: sq.Backend, BackendType: sq.BackendType,
			Model: sq.Model, Endpoint: sq.Endpoint, IsStream: sq.IsStream,
			IsSuccess: sq.IsSuccess, Scenario: sq.Scenario,
		},
	}
	shared, sharedArgs, err := filterSQL(investigation)
	if err != nil {
		return nil, err
	}
	args := append([]any{}, sharedArgs...)
	where := fmt.Sprintf("ts >= $%d AND ts < $%d%s", len(args)+3, len(args)+4, shared)
	countWhere := fmt.Sprintf("ts >= $%d AND ts < $%d%s", len(args)+1, len(args)+2, shared)
	args = append(args, from, to, from, to)
	var addExact func(column, value string)
	addExactOptional := func(column, value string) {
		if value != "" {
			addExact(column, value)
		}
	}
	addExact = func(column, value string) {
		args = append(args, value)
		where += fmt.Sprintf(" AND %s = $%d", column, len(args))
		countWhere += fmt.Sprintf(" AND %s = $%d", column, len(args)-2)
	}
	addExactOptional("request_id", sq.RequestID)
	addExactOptional("trace_id", sq.TraceID)
	addExactOptional("correlation_id", sq.CorrelationID)
	addExactOptional("session_id", sq.SessionID)
	addExactOptional("route_reason", sq.RouteReason)
	addExactOptional("final_model", sq.FinalModel)
	addExactOptional("api_key_name", sq.APIKeyName)
	addExactOptional("role", sq.Role)
	if sq.FallbackUsed != nil {
		args = append(args, *sq.FallbackUsed)
		where += fmt.Sprintf(" AND fallback_used = $%d", len(args))
		countWhere += fmt.Sprintf(" AND fallback_used = $%d", len(args)-2)
	}
	if sq.StatusCode != 0 {
		args = append(args, sq.StatusCode)
		where += fmt.Sprintf(" AND status_code = $%d", len(args))
		countWhere += fmt.Sprintf(" AND status_code = $%d", len(args)-2)
	}
	if sq.MinDurationMS > 0 {
		args = append(args, sq.MinDurationMS)
		where += fmt.Sprintf(" AND duration_ms >= $%d", len(args))
		countWhere += fmt.Sprintf(" AND duration_ms >= $%d", len(args)-2)
	}
	if sq.Q != "" {
		args = append(args, sq.Q)
		where += fmt.Sprintf(` AND (model ILIKE '%%' || $%d || '%%'
            OR COALESCE(error_message, '') ILIKE '%%' || $%d || '%%'
            OR request_id ILIKE '%%' || $%d || '%%')`, len(args), len(args), len(args))
		countWhere += fmt.Sprintf(` AND (model ILIKE '%%' || $%d || '%%'
            OR COALESCE(error_message, '') ILIKE '%%' || $%d || '%%'
            OR request_id ILIKE '%%' || $%d || '%%')`, len(args)-2, len(args)-2, len(args)-2)
	}
	var total int64
	if err := s.pool.QueryRow(ctx, "SELECT count(*) FROM fg_request_logs WHERE "+countWhere,
		append(append([]any{}, args[:len(sharedArgs)+2]...), args[len(sharedArgs)+4:]...)...).Scan(&total); err != nil {
		slog.Error("Explorer search count failed", "error", err)
		return nil, err
	}
	args = append(args, sq.Limit, sq.Offset)
	rows, err := s.pool.Query(ctx, fmt.Sprintf(searchSelect, len(sharedArgs)+1, len(sharedArgs)+2,
		len(sharedArgs)+1, len(sharedArgs)+2)+where+fmt.Sprintf(" ORDER BY ts DESC LIMIT $%d OFFSET $%d", len(args)-1, len(args)), args...)
	if err != nil {
		slog.Error("Explorer search rows failed", "error", err)
		return nil, err
	}
	defer rows.Close()
	resp := fromToResp(from, to, total, sq)
	resp.Rows = []SearchRow{}
	for rows.Next() {
		row, err := scanSearchRow(rows)
		if err != nil {
			return nil, err
		}
		resp.Rows = append(resp.Rows, row)
	}
	return resp, rows.Err()
}

const searchSelect = `
    SELECT id, ts, request_id, COALESCE(api_key_name,''), COALESCE(project_id,''),
        endpoint, is_stream, model, COALESCE(model_mapped,''), backend, backend_type,
        COALESCE(route_reason,''), COALESCE(route_receipt,''), COALESCE(trace_id,''), COALESCE(correlation_id,''),
        COALESCE(session_id,''), COALESCE(final_model,''), fallback_used,
        COALESCE(role,''), COALESCE(scenario,''), status_code, is_success,
        COALESCE(error_message,''), COALESCE(input_tokens,0), COALESCE(output_tokens,0),
        COALESCE(total_tokens,0), cost, duration_ms, ttft_ms, tpot_ms,
        COALESCE(chunk_count,0), tokens_per_sec, COALESCE(client_ip,''),
        COALESCE(user_agent,''), contains_pii,
        COALESCE(replay_original_request_id,''), COALESCE(replay_id,''),
        COALESCE((SELECT linked.request_id FROM fg_request_logs linked
            WHERE linked.replay_original_request_id = fg_request_logs.request_id
            AND linked.ts >= $%d AND linked.ts < $%d ORDER BY linked.ts DESC LIMIT 1), ''),
        (SELECT EXISTS(SELECT 1 FROM fg_request_logs original
            WHERE original.request_id = fg_request_logs.replay_original_request_id
            AND original.ts >= $%d AND original.ts < $%d))
    FROM fg_request_logs WHERE `

type searchScanner interface {
	Scan(dest ...any) error
}

func scanSearchRow(scanner searchScanner) (SearchRow, error) {
	var row SearchRow
	var replayID string
	var replayOriginalExists bool
	var timestamp time.Time
	err := scanner.Scan(&row.ID, &timestamp, &row.RequestID, &row.APIKeyName, &row.ProjectID,
		&row.Endpoint, &row.IsStream, &row.Model, &row.ModelMapped, &row.Backend, &row.BackendType,
		&row.RouteReason, &row.RouteReceipt, &row.TraceID, &row.CorrelationID, &row.SessionID, &row.FinalModel,
		&row.FallbackUsed, &row.Role, &row.Scenario, &row.StatusCode, &row.IsSuccess,
		&row.ErrorMessage, &row.InputTokens, &row.OutputTokens, &row.TotalTokens, &row.Cost,
		&row.DurationMS, &row.TTFTMS, &row.TPotMS, &row.ChunkCount, &row.TokensPerSec,
		&row.ClientIP, &row.UserAgent, &row.ContainsPII,
		&row.ReplayOriginalRequestID, &replayID, &row.ReplayRequestID, &replayOriginalExists)
	if err != nil {
		return SearchRow{}, err
	}
	row.TS = timestamp.Format(time.RFC3339Nano)
	row.ReplayLinkStatus = "not_linked"
	if row.ReplayOriginalRequestID != "" {
		row.ReplayLinkStatus = "linked"
		if replayID != "" && !replayOriginalExists {
			row.ReplayLinkStatus = "pending"
		}
	} else if row.ReplayRequestID != "" {
		row.ReplayLinkStatus = "linked"
	}
	row.CostState = "unknown"
	if row.Cost != nil {
		row.CostState = "recorded"
	}
	return row, nil
}

func fromToResp(from, to time.Time, total int64, sq SearchQuery) *SearchResponse {
	return &SearchResponse{From: from.Format(time.RFC3339), To: to.Format(time.RFC3339),
		Total: total, Limit: sq.Limit, Offset: sq.Offset}
}

// Payload is the /admin/api/logs/{id}/payload response: captured bodies with
// their storage split (jsonb vs raw) reconciled for the UI. Exactly one row
// is fetched — never in list queries (plan §8 guard).
type Payload struct {
	ID            string          `json:"id"`
	TS            string          `json:"ts"`
	ReqBody       json.RawMessage `json:"req_body,omitempty"`
	RespBody      json.RawMessage `json:"resp_body,omitempty"`
	ReqRaw        string          `json:"req_raw,omitempty"`
	RespRaw       string          `json:"resp_raw,omitempty"`
	ReqTruncated  bool            `json:"req_truncated"`
	RespTruncated bool            `json:"resp_truncated"`
	RespRawMime   string          `json:"resp_raw_mime,omitempty"`
}

// ChunkRow is one per-chunk timing record from fg_stream_chunks (G10).
type ChunkRow struct {
	Seq     int     `json:"seq"`
	TS      string  `json:"ts"`
	DeltaMS float64 `json:"delta_ms"`
	Bytes   int     `json:"bytes"`
}

// StreamChunks fetches a request's per-chunk timings by row id, ordered by
// seq. Empty slice (not an error) when the request predates chunk capture or
// capture.stream_chunks was off — the caller renders the tab gray.
func (s *Service) StreamChunks(ctx context.Context, id string) ([]ChunkRow, error) {
	rows, err := s.pool.Query(ctx, `
        SELECT seq, ts, delta_ms, bytes
        FROM fg_stream_chunks
        WHERE id = $1
        ORDER BY seq`, id)
	if err != nil {
		return nil, fmt.Errorf("stream chunks %s: %w", id, err)
	}
	defer rows.Close()
	out := []ChunkRow{}
	for rows.Next() {
		var c ChunkRow
		var ts time.Time
		if err := rows.Scan(&c.Seq, &ts, &c.DeltaMS, &c.Bytes); err != nil {
			return nil, fmt.Errorf("stream chunks %s: %w", id, err)
		}
		c.TS = ts.Format(time.RFC3339Nano)
		out = append(out, c)
	}
	return out, rows.Err()
}

var ErrReplayEvidenceUnavailable = errors.New("replay evidence unavailable")

type RequestEvidence struct {
	OriginalRequestID string
	Endpoint          string
}

// ReplayEvidence reads only the stored request evidence needed for replay.
func (s *Service) ReplayEvidence(ctx context.Context, id string) (RequestEvidence, []byte, error) {
	var evidence RequestEvidence
	var body []byte
	err := s.pool.QueryRow(ctx, `SELECT COALESCE(l.request_id, ''), COALESCE(l.endpoint, ''), p.req_body
        FROM fg_request_logs l JOIN fg_request_payloads p ON p.id = l.id AND p.ts = l.ts
        WHERE l.id = $1`, id).Scan(&evidence.OriginalRequestID, &evidence.Endpoint, &body)
	if err != nil {
		return RequestEvidence{}, nil, fmt.Errorf("replay evidence %s: %w", id, err)
	}
	if evidence.OriginalRequestID == "" || evidence.Endpoint == "" || len(body) == 0 || string(body) == "null" {
		return RequestEvidence{}, nil, fmt.Errorf("%w: request id, endpoint, and captured request body are required", ErrReplayEvidenceUnavailable)
	}
	slog.Info("replay evidence loaded", "request_id", evidence.OriginalRequestID, "endpoint", evidence.Endpoint)
	return evidence, body, nil
}

// Payload fetches a single request's captured bodies by row id.
func (s *Service) Payload(ctx context.Context, id string) (*Payload, error) {
	var p Payload
	var ts time.Time
	err := s.pool.QueryRow(ctx, `
        SELECT p.id, p.ts,
               p.req_body, p.resp_body,
               COALESCE(p.req_raw, ''), COALESCE(p.resp_raw, ''),
               p.req_truncated, p.resp_truncated, COALESCE(p.resp_raw_mime, '')
        FROM fg_request_payloads p
        WHERE p.id = $1`, id).Scan(
		&p.ID, &ts, &p.ReqBody, &p.RespBody, &p.ReqRaw, &p.RespRaw,
		&p.ReqTruncated, &p.RespTruncated, &p.RespRawMime)
	if err != nil {
		return nil, fmt.Errorf("payload %s: %w", id, err)
	}
	p.TS = ts.Format(time.RFC3339Nano)
	return &p, nil
}
