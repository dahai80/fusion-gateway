package server

import (
    "context"
    "errors"
    "net/http"
    "net/http/httptest"
    "strings"
    "testing"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/adapter"
    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/correlation"
    "github.com/fusion-gateway/fusion-gateway/internal/hardware"
    "github.com/fusion-gateway/fusion-gateway/internal/router"
    "github.com/fusion-gateway/fusion-gateway/internal/tokenizer"
)

// newTestServer770 mirrors the newTestServer755 harness: a minimal Server
// with withMiddleware usable directly, correlation enabled, routing pinned
// to mode=local so the chat path resolves the registered fusion-mlx provider.
func newTestServer770(t *testing.T) (*Server, *correlation.Memory) {
    t.Helper()
    cfg := config.DefaultConfig()
    cfg.Correlation.Enabled = true
    cfg.Routing.Mode = "local"
    snap := &config.ConfigSnapshot{Config: cfg, LoadedAt: time.Now()}
    restore := config.SetGlobalSnapshotForTest(snap)
    t.Cleanup(restore)
    hwCollector := hardware.NewCollector(&cfg.Hardware)
    s := &Server{
        cfg:         snap,
        pool:        adapter.NewPool(),
        hwCollector: hwCollector,
        router:      router.NewEngine(snap, hwCollector),
        tokEngine:   tokenizer.NewEngine(&cfg.Tokenizer, ""),
        startTime:   time.Now(),
        version:     "test-ver",
        activeReqs:  newActiveRequests(),
    }
    s.middlewareChain = func(next http.Handler) http.Handler { return next }
    mem := correlation.NewMemory(100)
    s.correlation = mem
    return s, mem
}

// Test770_ChatCancelStillStampsModel covers the previously-missed chat path:
// a non-stream /v1/chat/completions request whose client context dies before
// the upstream call completes. The handler used to return before any
// logEntry.Model stamp (the deep stamps live inside the stream/non-stream
// handlers), so fg_request_logs.model and the derived correlation row came
// out empty even though the request body carried the model. The early stamp
// after route/provider resolution (mirroring the /v1/messages plane) must
// fill model + backend on the correlation row.
func Test770_ChatCancelStillStampsModel(t *testing.T) {
    s, mem := newTestServer770(t)
    s.pool.Register("fusion-mlx", &mockProvider{
        name:    "fusion-mlx",
        healthy: true,
        chatErr: errors.New("upstream gone"),
    }, config.BackendConfig{Type: "fusion-mlx", Enabled: true, BaseURL: "http://localhost:0"})

    ctx, cancel := context.WithCancel(context.Background())
    cancel()
    body := `{"model":"qwen2.5-7b","messages":[{"role":"user","content":"hi"}]}`
    req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
    req = req.WithContext(ctx)
    req.Header.Set("X-Fusion-Correlation-Id", "cid-770-cancel")

    handler := s.withMiddleware(s.handleChatCompletions)
    rec := httptest.NewRecorder()
    handler(rec, req)

    rows, err := mem.GetByID("cid-770-cancel", 0)
    if err != nil || len(rows) != 1 {
        t.Fatalf("correlation rows = %d, err %v, want 1", len(rows), err)
    }
    row := rows[0]
    if row.Model != "qwen2.5-7b" {
        t.Fatalf("correlation model = %q, want qwen2.5-7b (empty = #770 regression)", row.Model)
    }
    if row.Backend != "fusion-mlx" {
        t.Fatalf("correlation backend = %q, want fusion-mlx", row.Backend)
    }
    if row.StatusCode != 200 {
        t.Fatalf("cancel-path status = %d, want 200 (implicit, nothing written)", row.StatusCode)
    }
}

// Test770_CountTokensRowCarriesModel covers the count_tokens family: the
// gateway has no /v1/messages/count_tokens endpoint, so the request falls
// through to the /v1/messages/ prefix route (handleStreamResume) and 404s.
// The model from the request body must still land on the correlation row.
func Test770_CountTokensRowCarriesModel(t *testing.T) {
    s, mem := newTestServer770(t)

    body := `{"model":"glm-5","messages":[{"role":"user","content":"hi"}]}`
    req := httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", strings.NewReader(body))
    req.Header.Set("X-Fusion-Correlation-Id", "cid-770-count")

    handler := s.withMiddleware(s.handleStreamResume)
    rec := httptest.NewRecorder()
    handler(rec, req)

    if rec.Code != http.StatusNotFound {
        t.Fatalf("count_tokens status = %d, want 404 (endpoint stays unimplemented)", rec.Code)
    }
    rows, err := mem.GetByID("cid-770-count", 0)
    if err != nil || len(rows) != 1 {
        t.Fatalf("correlation rows = %d, err %v, want 1", len(rows), err)
    }
    row := rows[0]
    if row.Model != "glm-5" {
        t.Fatalf("correlation model = %q, want glm-5 (empty = #770 count_tokens gap)", row.Model)
    }
}
