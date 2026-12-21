package server

// GW-003: streaming terminal failures are reported as HTTP success. SSE
// commits 200 before streaming, and request logs / identity reporting derive
// success from the committed status — so client cancels, write failures,
// watchdog stalls, and truncated streams all land as success rows. Handlers
// must stamp a terminal outcome on the request log entry; finalize must turn
// a non-clean outcome into a failure row without rewriting the committed
// SSE status.

import (
    "context"
    "errors"
    "net/http"
    "net/http/httptest"
    "testing"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/adapter"
    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/middleware"
    pb "github.com/fusion-gateway/fusion-gateway/internal/identity/pb"
    memorystore "github.com/fusion-gateway/fusion-gateway/internal/store/memory"
    "github.com/fusion-gateway/fusion-gateway/internal/router"
    "github.com/fusion-gateway/fusion-gateway/internal/store"
    "github.com/fusion-gateway/fusion-gateway/internal/tokenizer"
)

func memorystoreForGW003(t *testing.T) *memorystore.MemoryStore {
    t.Helper()
    cfg := config.DefaultConfig()
    return memorystore.NewMemoryStoreWithConfig(1000, cfg.Batch)
}

type failingWriterGW003 struct {
    header http.Header
}

func (w *failingWriterGW003) Header() http.Header {
    return w.header
}

func (w *failingWriterGW003) Write(p []byte) (int, error) {
    return 0, errors.New("simulated downstream write failure")
}

func (w *failingWriterGW003) WriteHeader(statusCode int) {}

func streamCtxWithEntryGW003(entry *store.RequestLog) context.Context {
    r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
    r = middleware.WithRequestLogContext(r, entry)
    return r.Context()
}

func TestGW003CanceledStreamStampsTerminalOutcome(t *testing.T) {
    provider := &mockProvider{name: "fusion-mlx", healthy: true, streamCh: make(chan adapter.StreamChunk, 1)}
    provider.streamCh <- adapter.StreamChunk{
        ID:      "chunk-gw003-cancel",
        Object:  "chat.completion.chunk",
        Model:   "qwen2.5-7b",
        Choices: []adapter.ChoiceDelta{{Index: 0, Delta: map[string]string{"content": "partial"}}},
    }
    s := newTestServerWithProvider("fusion-mlx", provider)
    s.router.SetLocalReady(true)

    entry := &store.RequestLog{ID: "gw003-cancel", StatusCode: 200}
    ctx, cancel := context.WithCancel(streamCtxWithEntryGW003(entry))
    defer cancel()
    done := make(chan struct{})
    go func() {
        defer close(done)
        s.handleStreamChat(ctx, httptest.NewRecorder(), provider, &adapter.ChatRequest{Model: "qwen2.5-7b", Stream: true}, &router.RouteDecision{Backend: router.LocalBackend}, tokenizer.TokenBudget{InputTokens: 4}, time.Now())
    }()
    time.Sleep(80 * time.Millisecond)
    cancel()
    select {
    case <-done:
    case <-time.After(5 * time.Second):
        t.Fatal("canceled stream handler did not return")
    }

    if entry.TerminalOutcome != "client_canceled" {
        t.Fatalf("terminal outcome = %q, want client_canceled (GW-003: cancel row looks like success)", entry.TerminalOutcome)
    }
}

func TestGW003WriteFailedStreamStampsTerminalOutcome(t *testing.T) {
    provider := &mockProvider{name: "fusion-mlx", healthy: true, streamCh: make(chan adapter.StreamChunk, 1)}
    provider.streamCh <- adapter.StreamChunk{
        ID:      "chunk-gw003-wf",
        Object:  "chat.completion.chunk",
        Model:   "qwen2.5-7b",
        Choices: []adapter.ChoiceDelta{{Index: 0, Delta: map[string]string{"content": "partial"}}},
    }
    close(provider.streamCh)
    s := newTestServerWithProvider("fusion-mlx", provider)
    s.router.SetLocalReady(true)

    entry := &store.RequestLog{ID: "gw003-wf", StatusCode: 200}
    ctx := streamCtxWithEntryGW003(entry)
    s.handleStreamChat(ctx, &failingWriterGW003{header: httptest.NewRecorder().Header()}, provider, &adapter.ChatRequest{Model: "qwen2.5-7b", Stream: true}, &router.RouteDecision{Backend: router.LocalBackend}, tokenizer.TokenBudget{InputTokens: 4}, time.Now())

    if entry.TerminalOutcome != "write_failed" {
        t.Fatalf("terminal outcome = %q, want write_failed", entry.TerminalOutcome)
    }
}

func TestGW003IncompleteStreamStampsTerminalOutcome(t *testing.T) {
    provider := &mockProvider{name: "fusion-mlx", healthy: true, streamCh: make(chan adapter.StreamChunk, 1)}
    provider.streamCh <- adapter.StreamChunk{
        ID:      "chunk-gw003-inc",
        Object:  "chat.completion.chunk",
        Model:   "qwen2.5-7b",
        Choices: []adapter.ChoiceDelta{{Index: 0, Delta: map[string]string{"content": "partial"}}},
    }
    close(provider.streamCh)
    s := newTestServerWithProvider("fusion-mlx", provider)
    s.router.SetLocalReady(true)

    entry := &store.RequestLog{ID: "gw003-inc", StatusCode: 200}
    ctx := streamCtxWithEntryGW003(entry)
    s.handleStreamChat(ctx, httptest.NewRecorder(), provider, &adapter.ChatRequest{Model: "qwen2.5-7b", Stream: true}, &router.RouteDecision{Backend: router.LocalBackend}, tokenizer.TokenBudget{InputTokens: 4}, time.Now())

    if entry.TerminalOutcome != "incomplete" {
        t.Fatalf("terminal outcome = %q, want incomplete (upstream closed without finish_reason)", entry.TerminalOutcome)
    }
}

func TestGW003FinalizeOutcomeOverridesSuccess(t *testing.T) {
    st := memorystoreForGW003(t)

    entry := &store.RequestLog{ID: "gw003-f1", StatusCode: 200, TerminalOutcome: "client_canceled"}
    middleware.FinalizeAndAppendLog(entry, st, time.Now(), "k")
    if entry.IsSuccess {
        t.Fatal("canceled stream with HTTP 200 must finalize as failure (GW-003)")
    }

    clean := &store.RequestLog{ID: "gw003-f2", StatusCode: 200}
    middleware.FinalizeAndAppendLog(clean, st, time.Now(), "k")
    if !clean.IsSuccess {
        t.Fatal("clean stream with HTTP 200 must finalize as success")
    }
}

func TestGW003IdentityStatusUsesTerminalOutcome(t *testing.T) {
    cases := []struct {
        name string
        entry store.RequestLog
        want pb.InferenceStatus
    }{
        {"clean 200", store.RequestLog{StatusCode: 200, IsSuccess: true}, pb.InferenceStatus_SUCCESS},
        {"canceled with 200", store.RequestLog{StatusCode: 200, IsSuccess: false, TerminalOutcome: "client_canceled"}, pb.InferenceStatus_CANCELED},
        {"write failed with 200", store.RequestLog{StatusCode: 200, IsSuccess: false, TerminalOutcome: "write_failed"}, pb.InferenceStatus_FAILED},
        {"incomplete with 200", store.RequestLog{StatusCode: 200, IsSuccess: false, TerminalOutcome: "incomplete"}, pb.InferenceStatus_FAILED},
        {"499", store.RequestLog{StatusCode: 499, IsSuccess: false}, pb.InferenceStatus_CANCELED},
        {"500", store.RequestLog{StatusCode: 500, IsSuccess: false}, pb.InferenceStatus_FAILED},
    }
    for _, tc := range cases {
        t.Run(tc.name, func(t *testing.T) {
            if got := identityStatusFor(&tc.entry); got != tc.want {
                t.Fatalf("status = %v, want %v", got, tc.want)
            }
        })
    }
}
