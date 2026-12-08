// #755 flywheel correlation layer, durable sink: fg_correlation_logs
// (metadata-only rows keyed by correlation id). Built only when
// correlation.enabled=true — the table is created lazily here, so an
// opt-out deployment touches no schema at all. Appends are async
// (bounded queue, drop-on-full) so the request finalize path never waits
// on PG; a failure logs and drops that record (advisory analytics tier,
// same contract as the ops emitter).
package pg

import (
    "context"
    "fmt"
    "log/slog"
    "sync/atomic"
    "time"

    "github.com/jackc/pgx/v5/pgxpool"

    "github.com/fusion-gateway/fusion-gateway/internal/correlation"
    "github.com/fusion-gateway/fusion-gateway/internal/lifecycle"
)

// CorrelationStore is the correlation.Store backed by PostgreSQL.
type CorrelationStore struct {
    pool *pgxpool.Pool
    queue chan correlation.Record
    worker *lifecycle.Worker
    closed atomic.Bool
    // dropped counts records shed on a full queue (visible in logs).
    dropped int64
}

// NewCorrelationStore connects a small pool, creates fg_correlation_logs if
// absent, and starts the async writer.
func NewCorrelationStore(dsn string, queueCapacity int) (*CorrelationStore, error) {
    poolCfg, err := pgxpool.ParseConfig(dsn)
    if err != nil {
        return nil, fmt.Errorf("correlation store: parse DSN: %w", err)
    }
    ApplyLockTimeout(poolCfg)
    poolCfg.MaxConns = 2
    poolCfg.MaxConnLifetime = time.Hour
    pool, err := pgxpool.NewWithConfig(context.Background(), poolCfg)
    if err != nil {
        return nil, fmt.Errorf("correlation store: connect: %w", err)
    }
    schema := `
        CREATE TABLE IF NOT EXISTS fg_correlation_logs (
            correlation_id text NOT NULL,
            ts timestamptz NOT NULL,
            model text NOT NULL DEFAULT '',
            backend text NOT NULL DEFAULT '',
            route_reason text NOT NULL DEFAULT '',
            request_type text NOT NULL DEFAULT '',
            tenant text NOT NULL DEFAULT '',
            status_code int NOT NULL DEFAULT 0,
            success boolean NOT NULL DEFAULT false,
            latency_ms real NOT NULL DEFAULT 0,
            ttft_ms real,
            input_tokens int NOT NULL DEFAULT 0,
            output_tokens int NOT NULL DEFAULT 0,
            total_tokens int NOT NULL DEFAULT 0,
            cached_tokens int NOT NULL DEFAULT 0,
            trace_id text,
            work_item_id text NOT NULL DEFAULT '',
            attempt_id text NOT NULL DEFAULT '',
            arm text NOT NULL DEFAULT '',
            idempotency_key text NOT NULL DEFAULT '',
            route_receipt text NOT NULL DEFAULT ''
        )`
    // #790: task-context columns on pre-existing tables (same ALTER
    // migration path as the trace_id/cached_tokens columns).
    for _, alter := range []string{
        `ALTER TABLE fg_correlation_logs ADD COLUMN IF NOT EXISTS work_item_id text NOT NULL DEFAULT ''`,
        `ALTER TABLE fg_correlation_logs ADD COLUMN IF NOT EXISTS attempt_id text NOT NULL DEFAULT ''`,
        `ALTER TABLE fg_correlation_logs ADD COLUMN IF NOT EXISTS arm text NOT NULL DEFAULT ''`,
        `ALTER TABLE fg_correlation_logs ADD COLUMN IF NOT EXISTS idempotency_key text NOT NULL DEFAULT ''`,
        // #800: routing receipt (metadata-only, RFC-012 2b).
        `ALTER TABLE fg_correlation_logs ADD COLUMN IF NOT EXISTS route_receipt text NOT NULL DEFAULT ''`,
    } {
        if _, err := pool.Exec(context.Background(), alter); err != nil {
            pool.Close()
            return nil, fmt.Errorf("correlation store: schema: %w", err)
        }
    }
    if _, err := pool.Exec(context.Background(), schema); err != nil {
        pool.Close()
        return nil, fmt.Errorf("correlation store: schema: %w", err)
    }
    for _, idx := range []string{
        `CREATE INDEX IF NOT EXISTS idx_fg_correlation_logs_id_ts ON fg_correlation_logs (correlation_id, ts)`,
        `CREATE INDEX IF NOT EXISTS idx_fg_correlation_logs_ts ON fg_correlation_logs (ts)`,
    } {
        if _, err := pool.Exec(context.Background(), idx); err != nil {
            pool.Close()
            return nil, fmt.Errorf("correlation store: index: %w", err)
        }
    }
    if queueCapacity <= 0 {
        queueCapacity = 1024
    }
    s := &CorrelationStore{
        pool:  pool,
        queue: make(chan correlation.Record, queueCapacity),
    }
    s.worker = lifecycle.Start(context.Background(), "pg-correlation-writer", s.writer)
    slog.Info("correlation store enabled", "table", "fg_correlation_logs",
        "queue_capacity", queueCapacity)
    return s, nil
}

// writer drains the queue; exits when Close stops the worker.
func (s *CorrelationStore) writer(ctx context.Context) {
    for {
        select {
        case <-ctx.Done():
            return
        case rec := <-s.queue:
            wctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
            _, err := s.pool.Exec(wctx, `
                INSERT INTO fg_correlation_logs
                    (correlation_id, ts, model, backend, route_reason, request_type,
                     tenant, status_code, success, latency_ms, ttft_ms,
                     input_tokens, output_tokens, total_tokens, cached_tokens, trace_id,
                     work_item_id, attempt_id, arm, idempotency_key, route_receipt)
                VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21)`,
                rec.CorrelationID, rec.Timestamp, rec.Model, rec.Backend,
                rec.RouteReason, rec.RequestType, rec.Tenant, rec.StatusCode,
                rec.Success, rec.LatencyMS, rec.TTFTMS, rec.InputTokens,
                rec.OutputTokens, rec.TotalTokens, rec.CachedTokens, rec.TraceID,
                rec.WorkItemID, rec.AttemptID, rec.Arm, rec.IdempotencyKey,
                rec.RouteReceipt)
            cancel()
            if err != nil {
                slog.Warn("correlation record insert failed", "error", err)
            }
        }
    }
}

// Append enqueues without blocking; a full queue drops the record (counted).
func (s *CorrelationStore) Append(rec correlation.Record) error {
    if s.closed.Load() {
        return nil
    }
    select {
    case s.queue <- rec:
    default:
        s.dropped++
        if s.dropped%100 == 1 {
            slog.Warn("correlation queue full, dropping records",
                "dropped_total", s.dropped)
        }
    }
    return nil
}

func (s *CorrelationStore) GetByID(id string, limit int) ([]correlation.Record, error) {
    if limit <= 0 {
        limit = 100
    }
    rows, err := s.pool.Query(context.Background(), `
        SELECT correlation_id, ts, model, backend, route_reason, request_type,
               tenant, status_code, success, latency_ms, ttft_ms,
               input_tokens, output_tokens, total_tokens, cached_tokens, trace_id,
               work_item_id, attempt_id, arm, idempotency_key, route_receipt
        FROM fg_correlation_logs
        WHERE correlation_id = $1
        ORDER BY ts DESC
        LIMIT $2`, id, limit)
    if err != nil {
        return nil, fmt.Errorf("correlation get: %w", err)
    }
    defer rows.Close()
    return scanCorrelationRows(rows)
}

func (s *CorrelationStore) Recent(window time.Duration, limit int) ([]correlation.Record, error) {
    if limit <= 0 {
        limit = 1000
    }
    rows, err := s.pool.Query(context.Background(), `
        SELECT correlation_id, ts, model, backend, route_reason, request_type,
               tenant, status_code, success, latency_ms, ttft_ms,
               input_tokens, output_tokens, total_tokens, cached_tokens, trace_id,
               work_item_id, attempt_id, arm, idempotency_key, route_receipt
        FROM fg_correlation_logs
        WHERE ts >= $1
        ORDER BY ts DESC
        LIMIT $2`, time.Now().Add(-window), limit)
    if err != nil {
        return nil, fmt.Errorf("correlation recent: %w", err)
    }
    defer rows.Close()
    return scanCorrelationRows(rows)
}

func (s *CorrelationStore) Aggregate(from, to time.Time) ([]correlation.AggregateRow, error) {
    rows, err := s.pool.Query(context.Background(), `
        SELECT to_char(date_trunc('day', ts), 'YYYY-MM-DD') AS day,
               model, tenant,
               count(*) AS request_count,
               coalesce(sum(input_tokens), 0)  AS input_tokens,
               coalesce(sum(output_tokens), 0) AS output_tokens,
               coalesce(sum(total_tokens), 0)  AS total_tokens,
               coalesce(sum(cached_tokens), 0) AS cached_tokens,
               avg(latency_ms) AS avg_latency_ms,
               count(*) FILTER (WHERE NOT success) AS error_count,
               count(*) FILTER (WHERE work_item_id <> '') AS attributed_count
        FROM fg_correlation_logs
        WHERE ts >= $1 AND ts <= $2
        GROUP BY 1, 2, 3
        ORDER BY 1, 2, 3`, from, to)
    if err != nil {
        return nil, fmt.Errorf("correlation aggregate: %w", err)
    }
    defer rows.Close()
    out := []correlation.AggregateRow{}
    for rows.Next() {
        var r correlation.AggregateRow
        if err := rows.Scan(&r.Day, &r.Model, &r.Tenant, &r.RequestCount,
            &r.InputTokens, &r.OutputTokens, &r.TotalTokens, &r.CachedTokens,
            &r.AvgLatencyMS, &r.ErrorCount, &r.AttributedCount); err != nil {
            return nil, fmt.Errorf("correlation aggregate scan: %w", err)
        }
        out = append(out, r)
    }
    return out, rows.Err()
}

// Purge deletes rows older than the cutoff (retention job).
func (s *CorrelationStore) Purge(before time.Time) (int64, error) {
    tag, err := s.pool.Exec(context.Background(),
        `DELETE FROM fg_correlation_logs WHERE ts < $1`, before)
    if err != nil {
        return 0, fmt.Errorf("correlation purge: %w", err)
    }
    return tag.RowsAffected(), nil
}

// Close stops accepting records, drains the queue, stops the writer, and
// releases the pool.
func (s *CorrelationStore) Close() {
    s.closed.Store(true)
    deadline := time.Now().Add(5 * time.Second)
    for len(s.queue) > 0 && time.Now().Before(deadline) {
        time.Sleep(10 * time.Millisecond)
    }
    s.worker.Stop()
    s.pool.Close()
}

func scanCorrelationRows(rows pgxRows) ([]correlation.Record, error) {
    out := []correlation.Record{}
    for rows.Next() {
        var r correlation.Record
        if err := rows.Scan(&r.CorrelationID, &r.Timestamp, &r.Model,
            &r.Backend, &r.RouteReason, &r.RequestType, &r.Tenant,
            &r.StatusCode, &r.Success, &r.LatencyMS, &r.TTFTMS,
            &r.InputTokens, &r.OutputTokens, &r.TotalTokens,
            &r.CachedTokens, &r.TraceID,
            &r.WorkItemID, &r.AttemptID, &r.Arm, &r.IdempotencyKey,
            &r.RouteReceipt); err != nil {
            return nil, fmt.Errorf("correlation scan: %w", err)
        }
        out = append(out, r)
    }
    return out, rows.Err()
}

// pgxRows is the minimal row-set surface both Query paths share (keeps
// scanCorrelationRows free of a concrete pgx import beyond the pool).
type pgxRows interface {
    Next() bool
    Scan(dest ...any) error
    Err() error
}
