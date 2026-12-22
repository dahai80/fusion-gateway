package server

// GW-006: legacy /v1/completions streaming invoked the stream implementation
// directly, bypassing the common stream slot cap (R10), the per-request
// duration ceiling (R9), and agent-task registration used by
// /v1/chat/completions. Parity tests: the legacy surface must enforce the
// same transport controls on its stream branch.

import (
    "net/http"
    "net/http/httptest"
    "strings"
    "testing"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/adapter"
    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/middleware"
)

func registerLegacyGW006(s *Server, name string, p adapter.Provider) {
    s.pool.Register(name, p, config.BackendConfig{Type: "fusion-mlx", Enabled: true, BaseURL: "http://localhost:0"})
}

func legacyStreamRequestGW006(taskID string) *http.Request {
    body := `{"model":"qwen-7b","prompt":"parity","stream":true}`
    r := httptest.NewRequest(http.MethodPost, "/v1/completions", strings.NewReader(body))
    r.Header.Set("Content-Type", "application/json")
    if taskID != "" {
        r = r.WithContext(middleware.InjectRequestID(r.Context(), taskID))
    }
    return r
}

func TestGW006LegacyStreamRespectsStreamSlotCap(t *testing.T) {
    provider := &mockProvider{name: "fusion-mlx", healthy: true, streamCh: make(chan adapter.StreamChunk, 1)}
    provider.streamCh <- adapter.StreamChunk{ID: "c", Object: "chat.completion.chunk", Model: "qwen-7b"}
    close(provider.streamCh)
    s := newTestServer()
    registerLegacyGW006(s, "fusion-mlx", provider)
    s.router.SetLocalReady(true)
    s.streamSem = make(chan struct{}, 1)
    // Occupy the only slot: a second stream must be rejected with 429.
    s.streamSem <- struct{}{}

    rec := httptest.NewRecorder()
    s.handleCompletions(rec, legacyStreamRequestGW006(""))
    if rec.Code != http.StatusTooManyRequests {
        t.Fatalf("legacy stream bypassed the global stream cap (GW-006): status=%d body=%s", rec.Code, rec.Body.String())
    }
}

func TestGW006LegacyStreamRespectsDurationCeiling(t *testing.T) {
    provider := &delayedStreamProvider{name: "fusion-mlx", chunks: chunksFor(50), delay: 100 * time.Millisecond}
    s := newTestServer()
    registerLegacyGW006(s, "fusion-mlx", provider)
    s.router.SetLocalReady(true)
    s.cfg.Config.Routing.Stream.MaxRequestDuration = 150 * time.Millisecond

    done := make(chan struct{})
    go func() {
        defer close(done)
        s.handleCompletions(httptest.NewRecorder(), legacyStreamRequestGW006(""))
    }()
    select {
    case <-done:
    case <-time.After(4 * time.Second):
        t.Fatal("legacy stream ignored the duration ceiling (GW-006): pump ran to natural drain")
    }
    if provider.sawCtx == nil || provider.sawCtx.Err() == nil {
        t.Fatalf("upstream ctx must observe the ceiling cancellation, got err=%v", provider.sawCtx.Err())
    }
}

func TestGW006LegacyStreamRegistersTaskCancel(t *testing.T) {
    provider := &delayedStreamProvider{name: "fusion-mlx", chunks: chunksFor(600), delay: 50 * time.Millisecond}
    s := newTestServer()
    registerLegacyGW006(s, "fusion-mlx", provider)
    s.router.SetLocalReady(true)
    s.taskRegistry = NewTaskRegistry()

    taskID := "gw006-legacy-task"
    done := make(chan struct{})
    go func() {
        defer close(done)
        s.handleCompletions(httptest.NewRecorder(), legacyStreamRequestGW006(taskID))
    }()

    deadline := time.Now().Add(2 * time.Second)
    for time.Now().Before(deadline) {
        if s.taskRegistry.Len() > 0 {
            break
        }
        time.Sleep(5 * time.Millisecond)
    }
    canceled, denied := s.taskRegistry.Cancel(taskID, "", true)
    if denied || !canceled {
        t.Fatalf("task cancel failed: canceled=%v denied=%v — legacy stream did not register its task (GW-006)", canceled, denied)
    }
    select {
    case <-done:
    case <-time.After(4 * time.Second):
        t.Fatal("legacy stream ignored explicit task cancellation (GW-006)")
    }
    if provider.sawCtx == nil || provider.sawCtx.Err() == nil {
        t.Fatalf("upstream ctx must observe the task cancellation, got err=%v", provider.sawCtx.Err())
    }
}
