package server

import (
	"context"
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
	"github.com/fusion-gateway/fusion-gateway/internal/middleware"
	persistpg "github.com/fusion-gateway/fusion-gateway/internal/persist/pg"
)

func TestReplayCorrelationPersistsBothDirections(t *testing.T) {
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
	name := "fusion_replay_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	_, err = admin.Exec(ctx, "CREATE DATABASE "+name)
	require.NoError(t, err)
	poolCfg, err := pgxpool.ParseConfig(dsn)
	require.NoError(t, err)
	poolCfg.ConnConfig.Database = name
	poolCfg.MaxConns = 4
	poolCfg.ConnConfig.RuntimeParams["statement_timeout"] = "10s"
	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	require.NoError(t, err)
	databaseDSN := fmt.Sprintf("host='%s' port=%d user='%s' password='%s' dbname='%s' sslmode=disable",
		strings.ReplaceAll(poolCfg.ConnConfig.Host, "'", "\\'"), poolCfg.ConnConfig.Port,
		strings.ReplaceAll(poolCfg.ConnConfig.User, "'", "\\'"), strings.ReplaceAll(poolCfg.ConnConfig.Password, "'", "\\'"), name)
	persistenceConfig := config.PersistenceConfig{
		Enabled: true,
		Postgres: config.PersistencePostgresConfig{
			MaxOpenConns: 4, MaxIdleConns: 1, ConnTimeoutSecs: 5,
		},
		Queue: config.PersistenceQueueConfig{
			Capacity: 16, BatchSize: 1, FlushIntervalMS: 10,
		},
		Capture: config.PersistenceCaptureConfig{
			RequestBody: true, ResponseBody: true, MaxBodyBytes: 4096,
		},
	}
	sink, err := persistpg.New(persistenceConfig, databaseDSN)
	require.NoError(t, err)
	t.Cleanup(func() {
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
	sink.Start(context.Background())
	s, _ := newTestServer755(t, false)
	persistenceSnapshot := *s.cfg
	persistenceSnapshot.Config.Persistence = persistenceConfig
	s.cfg = &persistenceSnapshot
	restore := config.SetGlobalSnapshotForTest(s.cfg)
	t.Cleanup(restore)
	s.SetPersistSink(sink)
	handler := s.withMiddleware(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"local-response","choices":[]}`))
	})
	original := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"local-test","messages":[]}`))
	original.Header.Set("X-Request-ID", "req-original-chain")
	handler(httptest.NewRecorder(), original)
	newReplayRequest := func(requestID string) *http.Request {
		request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"local-test","messages":[],"stream":false}`))
		request.Header.Set("X-Request-ID", requestID)
		request.Header.Set("X-Fusion-Replay-ID", requestID)
		request.Header.Set("X-Fusion-Replay-Original-Request-ID", "req-original-chain")
		return request
	}
	forged := newReplayRequest("replay-forged-chain")
	forged.Header.Set(middleware.TestReplayProofHeader(), "forged")
	handler(httptest.NewRecorder(), forged)

	deadline := time.Now().Add(5 * time.Second)
	for {
		var originalReplayID, forgedOriginalID, forgedReplayID string
		err = pool.QueryRow(ctx, `SELECT COALESCE(replay_id,'') FROM fg_request_logs WHERE request_id=$1`, "req-original-chain").Scan(&originalReplayID)
		if err == nil {
			err = pool.QueryRow(ctx, `SELECT COALESCE(replay_original_request_id,''), COALESCE(replay_id,'') FROM fg_request_logs WHERE request_id=$1`, "replay-forged-chain").Scan(&forgedOriginalID, &forgedReplayID)
		}
		if err == nil {
			require.Empty(t, originalReplayID, "original evidence must not be relabeled as a replay")
			require.Empty(t, forgedOriginalID, "direct clients must not forge replay lineage")
			require.Empty(t, forgedReplayID, "direct clients must not forge replay IDs")
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("asynchronous forged-lineage rejection did not become visible: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	trusted := newReplayRequest("replay-new-chain")
	middleware.MarkServerReplay(trusted)
	handler(httptest.NewRecorder(), trusted)
	deadline = time.Now().Add(5 * time.Second)
	for {
		var replayOriginalID, replayID string
		err = pool.QueryRow(ctx, `SELECT COALESCE(replay_original_request_id,''), COALESCE(replay_id,'') FROM fg_request_logs WHERE request_id=$1`, "replay-new-chain").Scan(&replayOriginalID, &replayID)
		if err == nil && replayOriginalID == "req-original-chain" && replayID == "replay-new-chain" {
			enqueued, written, dropped := sink.Stats()
			require.Zero(t, dropped)
			require.GreaterOrEqual(t, written, int64(3))
			require.GreaterOrEqual(t, enqueued, written)
			t.Log("trusted server replay correlation persisted while direct lineage headers were ignored")
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("asynchronous trusted replay correlation persistence did not become visible: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
