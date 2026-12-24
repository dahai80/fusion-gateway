package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/fusion-gateway/fusion-gateway/internal/config"
	"github.com/fusion-gateway/fusion-gateway/internal/insights"
	persistpg "github.com/fusion-gateway/fusion-gateway/internal/persist/pg"
)

type replayAuditRecorder struct {
	mu     sync.Mutex
	detail map[string]any
}

func (r *replayAuditRecorder) RecordEvent(level, event string, detail map[string]any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if event == "log_replayed" {
		r.detail = detail
	}
}

func (r *replayAuditRecorder) replayDetail() map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.detail
}

func TestReplayHandlerAuditsMetadataWithoutSecrets(t *testing.T) {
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
	name := "fusion_replay_handler_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	_, err = admin.Exec(ctx, "CREATE DATABASE "+name)
	require.NoError(t, err)
	poolCfg, err := pgxpool.ParseConfig(dsn)
	require.NoError(t, err)
	poolCfg.ConnConfig.Database = name
	poolCfg.MaxConns = 4
	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	require.NoError(t, err)
	databaseDSN := fmt.Sprintf("host='%s' port=%d user='%s' password='%s' dbname='%s' sslmode=disable",
		strings.ReplaceAll(poolCfg.ConnConfig.Host, "'", "\\'"), poolCfg.ConnConfig.Port,
		strings.ReplaceAll(poolCfg.ConnConfig.User, "'", "\\'"), strings.ReplaceAll(poolCfg.ConnConfig.Password, "'", "\\'"), name)
	persistenceConfig := config.PersistenceConfig{Postgres: config.PersistencePostgresConfig{
		MaxOpenConns: 4, MaxIdleConns: 1, ConnTimeoutSecs: 5,
	}}
	sink, err := persistpg.New(persistenceConfig, databaseDSN)
	require.NoError(t, err)
	for _, table := range []string{"fg_request_logs", "fg_request_payloads", "fg_stream_chunks"} {
		_, err = pool.Exec(ctx, fmt.Sprintf(`CREATE TABLE %s_default PARTITION OF %s DEFAULT`, table, table))
		require.NoError(t, err)
	}
	id := uuid.NewString()
	_, err = pool.Exec(ctx, `INSERT INTO fg_request_logs (id, ts, request_id, endpoint, request_type, is_stream, model, backend, backend_type, status_code, is_success) VALUES ($1, now(), $2, '/v1/completions', 'completion', true, 'm', 'b', 'local', 200, true)`, id, "req-handler-original")
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO fg_request_payloads (id, ts, req_body) SELECT id, ts, '{"prompt":"hello","stream":true,"api_key":"captured-secret"}'::jsonb FROM fg_request_logs WHERE id=$1`, id)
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
	var dispatchedBody []byte
	loopback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/v1/completions", r.URL.Path)
		dispatchedBody, err = io.ReadAll(r.Body)
		require.NoError(t, err)
		w.Header().Set("X-Request-ID", r.Header.Get("X-Request-ID"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"local-only","choices":[]}`))
	}))
	t.Cleanup(loopback.Close)
	listenerAddress := strings.TrimPrefix(loopback.URL, "http://")
	cfg := config.DefaultConfig()
	cfg.Server.Host = strings.Split(listenerAddress, ":")[0]
	fmt.Sscanf(strings.Split(listenerAddress, ":")[1], "%d", &cfg.Server.Port)
	cfg.Auth.MasterKey = "test-master-key-not-for-logging"
	restore := config.SetGlobalSnapshotForTest(&config.ConfigSnapshot{Config: cfg, LoadedAt: time.Now()})
	t.Cleanup(restore)
	h := NewHandler(nil, nil, "")
	h.SetInsightsService(service)
	audit := &replayAuditRecorder{}
	h.SetEventRecorder(audit)
	request := httptest.NewRequest(http.MethodPost, "/admin/api/insights/logs/"+id+"/replay", bytes.NewReader([]byte(`{"confirm_live":true,"client_timeout_ms":300000}`)))
	request = request.WithContext(WithAdminContext(request.Context(), &AdminClaims{Username: "test-operator", Role: "admin"}))
	recorder := httptest.NewRecorder()
	h.handleInsightsLogReplay(recorder, request, id)
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	var result ReplayResponse
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &result))
	require.Equal(t, "completed", result.Outcome)
	require.Equal(t, "req-handler-original", result.OriginalRequestID)
	require.Equal(t, result.ReplayID, result.NewRequestID)
	require.NotEqual(t, result.OriginalRequestID, result.NewRequestID)
	require.Regexp(t, `^replay-[0-9a-f]{32}$`, result.NewRequestID)
	require.Equal(t, []string{"stream_forced_false", "credentials_stripped"}, result.Transformations)
	require.Equal(t, 300000, result.EffectiveTimeoutMS)
	var normalized map[string]any
	require.NoError(t, json.Unmarshal(dispatchedBody, &normalized))
	require.Equal(t, false, normalized["stream"])
	require.NotContains(t, normalized, "api_key")
	detail := audit.replayDetail()
	require.Equal(t, result.OriginalRequestID, detail["original_request_id"])
	require.Equal(t, result.NewRequestID, detail["new_request_id"])
	require.Equal(t, "completed", detail["outcome"])
	require.Equal(t, "/v1/completions", detail["endpoint"])
	require.Equal(t, "test-operator", detail["actor"])
	serialized, err := json.Marshal(detail)
	require.NoError(t, err)
	for _, secret := range []string{"test-master-key-not-for-logging", "captured-secret", "local-only", "response", "body"} {
		require.NotContains(t, string(serialized), secret)
	}
	t.Log("real handler replay used only local loopback and redacted audit evidence")
}

func TestReplayHandlerWritesUncertainResultAfterClientDisconnect(t *testing.T) {
	h := NewHandler(nil, nil, "")
	audit := &replayAuditRecorder{}
	h.SetEventRecorder(audit)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	request := httptest.NewRequest(http.MethodPost, "/admin/api/insights/logs/id/replay", bytes.NewReader([]byte(`{"confirm_live":true}`))).WithContext(ctx)
	recorder := httptest.NewRecorder()
	result := &ReplayResponse{
		ReplayID: "replay-new", OriginalRequestID: "req-original", NewRequestID: "replay-new",
		Endpoint: "/v1/completions", Outcome: "client_disconnected",
	}
	h.writeReplayResult(recorder, request, result, "test-operator")
	require.Equal(t, http.StatusOK, recorder.Code)
	var decoded ReplayResponse
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &decoded))
	require.Equal(t, "client_disconnected", decoded.Outcome)
	require.Equal(t, "replay-new", decoded.NewRequestID)
	require.Empty(t, decoded.Response)
	detail := audit.replayDetail()
	require.Equal(t, "client_disconnected", detail["outcome"])
	require.Equal(t, "req-original", detail["original_request_id"])
	require.Equal(t, "replay-new", detail["new_request_id"])
	require.Equal(t, "/v1/completions", detail["endpoint"])
	require.Equal(t, "test-operator", detail["actor"])
}

func TestReplayHandlerRejectsEmptyBodyBeforeEvidenceAccess(t *testing.T) {
	h := NewHandler(nil, nil, "")
	h.SetInsightsService(&insights.Service{})
	recorder := httptest.NewRecorder()
	h.handleInsightsLogReplay(recorder, httptest.NewRequest(http.MethodPost, "/admin/api/insights/logs/id/replay", nil), "id")
	require.Equal(t, http.StatusBadRequest, recorder.Code)
	require.Contains(t, recorder.Body.String(), "confirm_live:true")
}

func TestReplayNewRequestIDsUseCryptoRandomShape(t *testing.T) {
	seen := make(map[string]bool, 128)
	for range 128 {
		id, err := newReplayRequestID()
		require.NoError(t, err)
		require.Regexp(t, `^replay-[0-9a-f]{32}$`, id)
		require.False(t, seen[id])
		seen[id] = true
	}
}
