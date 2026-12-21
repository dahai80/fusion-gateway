package server

// GW-005: resumable streams escape explicit cancellation and duration
// ceilings. liveCtx roots in shutdownCtx and ignores the request ctx by
// design (client-disconnect tolerance), but that also swallows the two
// administrative signals: the R9 per-request duration ceiling and the
// /v1/agent/tasks/{id}/cancel cancel-func registered on a request-ctx child.
// A canceled task or an expired ceiling must release the local generation
// and its slot; the client-disconnect tolerance must survive.

import (
    "context"
    "net/http/httptest"
    "testing"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/adapter"
    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/middleware"
    "github.com/fusion-gateway/fusion-gateway/internal/router"
    "github.com/fusion-gateway/fusion-gateway/internal/tokenizer"
)

// TestGW005ResumableDeadlineReleasesPump: the R9 max-request-duration ceiling
// must abort the decoupled pump. Natural drain would take chunks*delay; the
// handler must return promptly after the ceiling fires instead.
func TestGW005ResumableDeadlineReleasesPump(t *testing.T) {
    s := newResumableTestServer(t)
    s.cfg.Config.Routing.Stream.MaxRequestDuration = 150 * time.Millisecond
    s.taskRegistry = NewTaskRegistry()

    chunks := chunksFor(60)
    provider := &delayedStreamProvider{name: "fusion-mlx", chunks: chunks, delay: 100 * time.Millisecond}
    s.pool.Register("fusion-mlx", provider, config.BackendConfig{Type: "fusion-mlx", Enabled: true})

    ctx := middleware.InjectRequestID(context.Background(), "gw005-deadline")
    done := make(chan struct{})
    go func() {
        defer close(done)
        s.handleStreamChatResumable(ctx, httptest.NewRecorder(), provider, &adapter.ChatRequest{Model: "qwen-7b", Stream: true}, &router.RouteDecision{Backend: router.LocalBackend}, tokenizer.TokenBudget{InputTokens: 4}, time.Now())
    }()
    select {
    case <-done:
    case <-time.After(5 * time.Second):
        t.Fatal("resumable stream ignored the duration ceiling (GW-005): pump ran to natural drain")
    }
    if provider.sawCtx == nil || provider.sawCtx.Err() == nil {
        t.Fatalf("upstream live ctx must observe the deadline cancellation, got err=%v", provider.sawCtx.Err())
    }
}

// TestGW005ResumableTaskCancelAbortsPump: the agent-task cancel endpoint
// cancels a request-ctx child — the resumable pump must relay that signal
// into liveCtx so the local generation and slot release.
func TestGW005ResumableTaskCancelAbortsPump(t *testing.T) {
    s := newResumableTestServer(t)
    s.taskRegistry = NewTaskRegistry()

    chunks := chunksFor(600)
    provider := &delayedStreamProvider{name: "fusion-mlx", chunks: chunks, delay: 50 * time.Millisecond}
    s.pool.Register("fusion-mlx", provider, config.BackendConfig{Type: "fusion-mlx", Enabled: true})

    taskID := "gw005-cancel-task"
    ctx := middleware.InjectRequestID(context.Background(), taskID)
    done := make(chan struct{})
    go func() {
        defer close(done)
        s.handleStreamChatResumable(ctx, httptest.NewRecorder(), provider, &adapter.ChatRequest{Model: "qwen-7b", Stream: true}, &router.RouteDecision{Backend: router.LocalBackend}, tokenizer.TokenBudget{InputTokens: 4}, time.Now())
    }()

    // Wait until the handler registered its cancel func, then cancel.
    deadline := time.Now().Add(2 * time.Second)
    for time.Now().Before(deadline) {
        if s.taskRegistry.Len() > 0 {
            break
        }
        time.Sleep(5 * time.Millisecond)
    }
    canceled, denied := s.taskRegistry.Cancel(taskID, "", true)
    if denied || !canceled {
        t.Fatalf("task cancel failed: canceled=%v denied=%v — resumable handler did not register its cancel func", canceled, denied)
    }
    select {
    case <-done:
    case <-time.After(5 * time.Second):
        t.Fatal("resumable stream ignored explicit task cancellation (GW-005)")
    }
    if provider.sawCtx == nil || provider.sawCtx.Err() == nil {
        t.Fatalf("upstream live ctx must observe the task cancellation, got err=%v", provider.sawCtx.Err())
    }
}
