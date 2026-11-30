// #752 R4: joint traffic export for the local-first data flywheel —
// fg_request_logs rows (usage + latency + traffic-shape features) streamed
// as JSONL over a time window for offline drafter-training / routing-model
// analysis. Streaming: rows are written as they scan, capped by window and
// row limit.
package insights

import (
    "context"
    "encoding/json"
    "fmt"
    "io"
    "time"

    "github.com/jackc/pgx/v5"
)

// ExportRow is one JSONL line: usage joined with latency + the #752
// traffic-shape features. Field names match the fg_request_logs columns
// (snake_case) so offline tools key on one vocabulary.
type ExportRow struct {
    TS          string  `json:"ts"`
    RequestID   string  `json:"request_id"`
    APIKeyName  string  `json:"api_key_name,omitempty"`
    SessionID   string  `json:"session_id,omitempty"`
    TraceID     string  `json:"trace_id,omitempty"`
    Endpoint    string  `json:"endpoint"`
    RequestType string  `json:"request_type"`
    IsStream    bool    `json:"is_stream"`
    Model       string  `json:"model"`
    Backend     string  `json:"backend"`
    BackendType string  `json:"backend_type"`
    RouteReason string  `json:"route_reason,omitempty"`
    StatusCode  int     `json:"status_code"`
    IsSuccess   bool    `json:"is_success"`
    InputTokens int     `json:"input_tokens"`
    OutputTokens int    `json:"output_tokens"`
    TotalTokens int     `json:"total_tokens"`
    CachedTokens int    `json:"cached_tokens"`
    CostUSD     float64 `json:"cost_usd"`
    DurationMS  float64 `json:"duration_ms"`
    TTFTMS      float64 `json:"ttft_ms"`
    TPotMS      float64 `json:"tpot_ms"`
    // Traffic-shape features (#752 R1/R2). Empty strings/0 mean unset.
    PromptSHA256   string  `json:"prompt_sha256,omitempty"`
    PromptLenBucket string `json:"prompt_len_bucket,omitempty"`
    MaxTokens      int     `json:"max_tokens"`
    Temperature    float64 `json:"temperature"`
    ToolsCount     int     `json:"tools_count"`
    PrefixOverlap  float64 `json:"prefix_overlap"`
}

// Export scans the window newest-last and writes JSONL rows to w. The
// caller owns caps: windowHours bounds the lookback (max 24*30), limit caps
// rows (max 100k). Returns the number of rows written.
func (s *Service) Export(ctx context.Context, w io.Writer, windowHours, limit int) (int64, error) {
    if windowHours <= 0 {
        windowHours = 24
    }
    if windowHours > 24*30 {
        windowHours = 24 * 30
    }
    if limit <= 0 {
        limit = 10000
    }
    if limit > 100000 {
        limit = 100000
    }
    since := time.Now().UTC().Add(-time.Duration(windowHours) * time.Hour)

    rows, err := s.pool.Query(ctx, `
        SELECT ts, request_id, api_key_name, session_id, trace_id,
               endpoint, request_type, is_stream,
               model, backend, backend_type, route_reason,
               status_code, is_success,
               input_tokens, output_tokens, total_tokens, cached_tokens,
               cost_usd, duration_ms, ttft_ms, tpot_ms,
               prompt_sha256, prompt_len_bucket, max_tokens, temperature,
               tools_count, prefix_overlap
        FROM fg_request_logs
        WHERE ts >= $1
        ORDER BY ts ASC, id ASC
        LIMIT $2`, since, limit)
    if err != nil {
        return 0, fmt.Errorf("export query: %w", err)
    }
    defer rows.Close()

    enc := json.NewEncoder(w)
    var count int64
    for rows.Next() {
        var r ExportRow
        var ts time.Time
        var sessionID, traceID, routeReason, promptSHA, bucket *string
        var maxTokens, toolsCount *int
        var temperature, prefixOverlap *float64
        var durationMS, ttftMS, tpotMS *float64
        var costUSD *float64
        if err := rows.Scan(&ts, &r.RequestID, &r.APIKeyName, &sessionID,
            &traceID, &r.Endpoint, &r.RequestType, &r.IsStream,
            &r.Model, &r.Backend, &r.BackendType, &routeReason,
            &r.StatusCode, &r.IsSuccess,
            &r.InputTokens, &r.OutputTokens, &r.TotalTokens, &r.CachedTokens,
            &costUSD, &durationMS, &ttftMS, &tpotMS,
            &promptSHA, &bucket, &maxTokens, &temperature,
            &toolsCount, &prefixOverlap); err != nil {
            return count, fmt.Errorf("export scan: %w", err)
        }
        r.TS = ts.UTC().Format(time.RFC3339Nano)
        if sessionID != nil {
            r.SessionID = *sessionID
        }
        if traceID != nil {
            r.TraceID = *traceID
        }
        if routeReason != nil {
            r.RouteReason = *routeReason
        }
        if costUSD != nil {
            r.CostUSD = *costUSD
        }
        if durationMS != nil {
            r.DurationMS = *durationMS
        }
        if ttftMS != nil {
            r.TTFTMS = *ttftMS
        }
        if tpotMS != nil {
            r.TPotMS = *tpotMS
        }
        if promptSHA != nil {
            r.PromptSHA256 = *promptSHA
        }
        if bucket != nil {
            r.PromptLenBucket = *bucket
        }
        if maxTokens != nil {
            r.MaxTokens = *maxTokens
        }
        if temperature != nil {
            r.Temperature = *temperature
        }
        if toolsCount != nil {
            r.ToolsCount = *toolsCount
        }
        if prefixOverlap != nil {
            r.PrefixOverlap = *prefixOverlap
        }
        if err := enc.Encode(&r); err != nil {
            return count, fmt.Errorf("export encode: %w", err)
        }
        count++
    }
    if err := rows.Err(); err != nil && err != pgx.ErrNoRows {
        return count, fmt.Errorf("export rows: %w", err)
    }
    return count, nil
}
