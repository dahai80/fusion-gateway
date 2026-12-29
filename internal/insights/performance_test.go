package insights

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

type explainCapture struct {
	ctx    context.Context
	inner  RowQuery
	label  string
	t      *testing.T
	plans  int
	serial int
}

func (c *explainCapture) explain(sql string, args []any) {
	c.t.Helper()
	c.serial++
	var raw []byte
	require.NoError(c.t, c.inner.QueryRow(c.ctx, "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+sql, args...).Scan(&raw))
	var plans []struct {
		Plan struct {
			ActualTotalTime float64 `json:"Actual Total Time"`
		} `json:"Plan"`
		ExecutionTime float64 `json:"Execution Time"`
	}
	require.NoError(c.t, json.Unmarshal(raw, &plans))
	require.Len(c.t, plans, 1)
	c.t.Logf("query-plan %s statement=%d execution_ms=%.3f root_total_ms=%.3f plan=%s", c.label, c.serial, plans[0].ExecutionTime, plans[0].Plan.ActualTotalTime, raw)
	c.plans++
}

func (c *explainCapture) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	c.explain(sql, args)
	return c.inner.Query(ctx, sql, args...)
}

func (c *explainCapture) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	c.explain(sql, args)
	return c.inner.QueryRow(ctx, sql, args...)
}

type measuredPool struct {
	capture *explainCapture
}

func (p measuredPool) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	return p.capture.Query(ctx, sql, args...)
}

func (p measuredPool) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return p.capture.QueryRow(ctx, sql, args...)
}

func (p measuredPool) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, errors.New("measured read pool does not execute writes")
}

func (p measuredPool) Ping(context.Context) error {
	return nil
}

func (p measuredPool) Close() {}

func TestInvestigationQueryPlans(t *testing.T) {
	if os.Getenv("FUSION_GW_INSIGHTS_PERF") != "1" {
		t.Skip("set FUSION_GW_INSIGHTS_PERF=1 to run representative-scale query-plan measurements")
	}
	ctx, pool, _ := newIsolatedInsightsDB(t)
	const rowCount = 10000
	base := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	require.NoError(t, seedInvestigationPerformanceRows(ctx, pool, base, rowCount))
	_, err := pool.Exec(ctx, "ANALYZE fg_request_logs")
	require.NoError(t, err)
	t.Logf("measurement environment go=%s postgres=isolated synthetic_request_rows=%d window=2026-12-21T00:00:00Z/2026-12-22T00:00:00Z", runtime.Version(), rowCount)

	from := base.Format(time.RFC3339)
	to := base.Add(24 * time.Hour).Format(time.RFC3339)
	investigation := Investigation{
		Window:     InvestigationWindow{From: from, To: to, Timezone: "UTC", Granularity: "hour"},
		Population: PopulationGeneration,
	}
	parsed, err := ParseInvestigation(investigation, base.Add(48*time.Hour))
	require.NoError(t, err)

	measure := func(label string, run func(RowQuery) error) {
		t.Run(label, func(t *testing.T) {
			capture := &explainCapture{ctx: ctx, inner: pool, label: label, t: t}
			require.NoError(t, run(capture))
			require.Positive(t, capture.plans)
		})
	}
	newMeasuredService := func(db RowQuery) *Service {
		return &Service{pool: measuredPool{capture: db.(*explainCapture)}}
	}
	measure("search_count_and_rows", func(db RowQuery) error {
		_, err := newMeasuredService(db).Search(ctx, SearchQuery{From: from, To: to, Model: "fixture-model-1", Limit: 50})
		return err
	})
	measure("compare_overlap_counts_and_aggregate", func(db RowQuery) error {
		_, err := newMeasuredService(db).Compare(ctx, from, to, "", 0, 0, true)
		return err
	})
	measure("latency_timezone_buckets_and_coverage", func(db RowQuery) error {
		_, err := newMeasuredService(db).Latency(ctx, from, to, "hour", "", "", "", "UTC")
		return err
	})
	measure("slo_joint_attainment", func(db RowQuery) error {
		threshold := &SLOThreshold{TargetMS: 500, AttainmentPct: floatPointer(95), Streaming: boolPointer(true)}
		_, err := newMeasuredService(db).querySLO(ctx, parsed, sloThresholds(SLOConfig{TTFT: threshold}))
		return err
	})
	measure("export_preflight_and_deterministic_rows", func(db RowQuery) error {
		return ExportInvestigation(ctx, db, &bytes.Buffer{}, ExportRequest{Investigation: parsed, Limit: 1000}, ExportMetadata{}, DefaultExportLimit)
	})
}

func floatPointer(value float64) *float64 {
	return &value
}

func boolPointer(value bool) *bool {
	return &value
}

func seedInvestigationPerformanceRows(ctx context.Context, pool *pgxpool.Pool, base time.Time, rowCount int) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin performance seed: %w", err)
	}
	defer tx.Rollback(ctx)
	_, err = tx.Exec(ctx, `CREATE TEMP TABLE investigation_performance_seed (
		id uuid, ts timestamptz, request_id text, endpoint text, request_type text,
		is_stream boolean, model text, backend text, backend_type text, status_code int,
		is_success boolean, input_tokens int, output_tokens int, total_tokens int,
		cost numeric(12,6), duration_ms real, ttft_ms real, tpot_ms real,
		tpot_p95_ms real, chunk_count int, tokens_per_sec real,
		replay_original_request_id text, replay_id text
	) ON COMMIT DROP`)
	if err != nil {
		return fmt.Errorf("create performance seed table: %w", err)
	}
	rows := make([][]any, 0, rowCount)
	for index := 0; index < rowCount; index++ {
		streaming := index%2 == 0
		success := index%20 != 0
		status := 200
		if !success {
			status = 500
		}
		var cost *float64
		if index%10 != 0 {
			value := float64(index%17) / 1000
			cost = &value
		}
		requestID := fmt.Sprintf("perf-%08d", index)
		var replayOriginal, replayID *string
		if index%100 == 0 {
			value := fmt.Sprintf("perf-%08d", index+1)
			replayOriginal = &value
		}
		if index%100 == 1 {
			value := fmt.Sprintf("replay-%032x", index)
			replayID = &value
		}
		backend := "fusion-mlx"
		backendType := "local"
		if index%3 == 0 {
			backend = "cloud-fixture"
			backendType = "cloud"
		}
		var ttft, tpot *float64
		if index%10 != 0 {
			ttftValue := 50 + float64(index%200)
			ttft = &ttftValue
		}
		if index%5 != 0 {
			tpotValue := 10 + float64(index%40)
			tpot = &tpotValue
		}
		rows = append(rows, []any{
			fmt.Sprintf("00000000-0000-0000-0000-%012x", index), base.Add(time.Duration(index%1440) * time.Minute), requestID,
			"/v1/chat/completions", "chat", streaming, fmt.Sprintf("fixture-model-%d", index%4), backend, backendType,
			status, success, 100 + index%2000, 50 + index%500, 150 + index%2500, cost,
			100 + float64(index%1000), ttft, tpot, 20.0, 10 + index%100, 10 + float64(index%80), replayOriginal, replayID,
		})
	}
	_, err = tx.CopyFrom(ctx, pgx.Identifier{"investigation_performance_seed"}, []string{
		"id", "ts", "request_id", "endpoint", "request_type", "is_stream", "model", "backend", "backend_type",
		"status_code", "is_success", "input_tokens", "output_tokens", "total_tokens", "cost", "duration_ms",
		"ttft_ms", "tpot_ms", "tpot_p95_ms", "chunk_count", "tokens_per_sec", "replay_original_request_id", "replay_id",
	}, pgx.CopyFromRows(rows))
	if err != nil {
		return fmt.Errorf("copy performance seed: %w", err)
	}
	_, err = tx.Exec(ctx, `INSERT INTO fg_request_logs (
		id, ts, request_id, endpoint, request_type, is_stream, model, backend, backend_type,
		status_code, is_success, input_tokens, output_tokens, total_tokens, cost, duration_ms,
		ttft_ms, tpot_ms, tpot_p95_ms, chunk_count, tokens_per_sec, replay_original_request_id, replay_id
	) SELECT * FROM investigation_performance_seed`)
	if err != nil {
		return fmt.Errorf("insert performance rows: %w", err)
	}
	return tx.Commit(ctx)
}
