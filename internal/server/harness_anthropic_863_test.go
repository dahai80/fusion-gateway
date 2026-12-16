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
    "github.com/fusion-gateway/fusion-gateway/internal/harness"
    "github.com/fusion-gateway/fusion-gateway/internal/middleware"
)

type harnessMessagesProvider863 struct {
    harnessCancelProvider863
    err    error
    events chan adapter.AnthropicStreamEvent
    lastReq *adapter.AnthropicRequest
}

func (p *harnessMessagesProvider863) Messages(_ context.Context, req *adapter.AnthropicRequest) (*adapter.AnthropicResponse, error) {
    copied := *req
    p.lastReq = &copied
    return nil, p.err
}

func (p *harnessMessagesProvider863) StreamMessages(_ context.Context, req *adapter.AnthropicRequest) (<-chan adapter.AnthropicStreamEvent, error) {
    copied := *req
    p.lastReq = &copied
    return p.events, p.err
}

func newHarnessMessageProvider863() *harnessMessagesProvider863 {
    return &harnessMessagesProvider863{
        harnessCancelProvider863: harnessCancelProvider863{started: make(chan struct{}), chunks: make(chan adapter.StreamChunk)},
        events: make(chan adapter.AnthropicStreamEvent),
    }
}

func Test863LegacyCompletionsBudgetDenied(t *testing.T) {
    socketPath := startHarnessPrePeer863(t, func(call harnessRPC863) any {
        return map[string]any{"proceed": false, "reason": "budget exhausted", "spent_tokens": 11, "limit_tokens": 10}
    })
    provider := &mockProvider{name: "fusion-mlx", healthy: true, chatResp: &adapter.ChatResponse{Model: "test-model"}}
    s := newTestServerWithProvider("fusion-mlx", provider)
    s.harness = harness.NewManager()
    if err := s.harness.Configure(config.HarnessConfig{Enabled: true, SocketPath: socketPath, WALDir: t.TempDir(), Timeout: 50 * time.Millisecond}); err != nil {
        t.Fatal(err)
    }
    t.Cleanup(s.harness.Close)
    req := httptest.NewRequest(http.MethodPost, "/v1/completions", strings.NewReader(`{"model":"test-model","prompt":"hello"}`))
    rec := httptest.NewRecorder()
    s.handleCompletions(rec, req)
    if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "L3_GLOBAL_BUDGET_EXHAUSTED") {
        t.Fatalf("legacy completions bypassed budget denial: %d %s", rec.Code, rec.Body.String())
    }
}

func Test863AnthropicPreLLMBudgetDenied(t *testing.T) {
    socketPath := startHarnessPrePeer863(t, func(call harnessRPC863) any {
        return map[string]any{"proceed": false, "reason": "budget exhausted", "spent_tokens": 11, "limit_tokens": 10}
    })
    provider := &mockProvider{name: "fusion-mlx", healthy: true, chatResp: &adapter.ChatResponse{Model: "test-model"}}
    s := newTestServerWithProvider("fusion-mlx", provider)
    s.harness = harness.NewManager()
    if err := s.harness.Configure(config.HarnessConfig{Enabled: true, SocketPath: socketPath, WALDir: t.TempDir(), Timeout: 50 * time.Millisecond}); err != nil {
        t.Fatal(err)
    }
    t.Cleanup(s.harness.Close)
    req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"test-model","max_tokens":4,"messages":[{"role":"user","content":"hello"}]}`))
    rec := httptest.NewRecorder()
    s.handleAnthropicMessages(rec, req)
    if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "L3_GLOBAL_BUDGET_EXHAUSTED") {
        t.Fatalf("Anthropic messages bypassed budget denial: %d %s", rec.Code, rec.Body.String())
    }
}

func Test863AnthropicNativeCompactionApplied(t *testing.T) {
    socketPath := startHarnessPrePeer863(t, func(call harnessRPC863) any {
        return map[string]any{
            "proceed": true, "spent_tokens": 0, "limit_tokens": 1000,
            "messages": []map[string]any{{"role": "system", "content": "compacted-system"}, {"role": "user", "content": "compacted-user"}},
        }
    })
    provider := newHarnessMessageProvider863()
    provider.err = errors.New("stop after capture")
    s := newTestServer()
    s.cfg.Config.Routing.Mode = "local"
    s.pool.Register("fusion-mlx", provider, config.BackendConfig{Type: "anthropic", BaseURL: "http://localhost:0", Enabled: true})
    s.harness = harness.NewManager()
    if err := s.harness.Configure(config.HarnessConfig{Enabled: true, SocketPath: socketPath, WALDir: t.TempDir(), Timeout: 50 * time.Millisecond}); err != nil {
        t.Fatal(err)
    }
    t.Cleanup(s.harness.Close)
    req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"test-model","max_tokens":16,"thinking":{"type":"enabled","budget_tokens":8},"system":"original-system","messages":[{"role":"user","content":"original-user"}]}`))
    req = req.WithContext(config.WithSnapshot(req.Context(), s.cfg))
    rec := httptest.NewRecorder()
    s.handleAnthropicMessages(rec, req)
    if provider.lastReq == nil {
        t.Fatalf("native provider did not receive request: %d %s", rec.Code, rec.Body.String())
    }
    if system, ok := provider.lastReq.System.(string); !ok || system != "compacted-system" || len(provider.lastReq.Messages) != 1 {
        t.Fatalf("native compaction was not forwarded: %#v", provider.lastReq)
    }
    if len(provider.lastReq.Messages[0].Content) != 1 || provider.lastReq.Messages[0].Content[0].Text != "compacted-user" {
        t.Fatalf("unexpected compacted native content: %#v", provider.lastReq.Messages[0].Content)
    }
    if provider.lastReq.Thinking == nil || provider.lastReq.Thinking.Type != "enabled" || provider.lastReq.Thinking.BudgetTokens != 8 {
        t.Fatalf("compaction dropped thinking configuration: %#v", provider.lastReq.Thinking)
    }
}

func Test863AnthropicNonStreamErrorEmitsPost(t *testing.T) {
    socketPath := shortServerSocket863(t)
    events := make(chan harness.PostLLMEvent, 1)
    listener := startHarnessPostPeer863(t, socketPath, events)
    defer listener.Close()
    provider := newHarnessMessageProvider863()
    provider.err = errors.New("upstream failed")
    s := newTestServer()
    s.harness = harness.NewManager()
    if err := s.harness.Configure(config.HarnessConfig{Enabled: true, SocketPath: socketPath, WALDir: t.TempDir(), RetryBackoff: time.Millisecond}); err != nil {
        t.Fatal(err)
    }
    t.Cleanup(s.harness.Close)
    req := &adapter.AnthropicRequest{Model: "test-model", MaxTokens: 4}
    s.handleNonStreamAnthropicMessages(harnessWithStart(context.Background(), time.Now()), httptest.NewRecorder(), provider, req)
    select {
    case event := <-events:
        if event.Error != "upstream_error" || event.Abort {
            t.Fatalf("wrong Anthropic error event: %#v", event)
        }
    case <-time.After(time.Second):
        t.Fatal("Anthropic error did not emit post_llm event")
    }
}

func Test863AnthropicStreamTerminalEmitsPost(t *testing.T) {
    tests := []struct {
        name      string
        cancel    bool
        stop      bool
        wantAbort bool
        wantError string
        input     int
        output    int
        cached    int
    }{
        {name: "success", stop: true, input: 16, output: 7, cached: 4},
        {name: "cancel", cancel: true, wantAbort: true, wantError: "client_canceled", input: 8, output: 2},
        {name: "upstream_eof", wantError: "upstream_error", input: 7, output: 1},
    }
    for _, test := range tests {
        t.Run(test.name, func(t *testing.T) {
            socketPath := shortServerSocket863(t)
            events := make(chan harness.PostLLMEvent, 1)
            listener := startHarnessPostPeer863(t, socketPath, events)
            defer listener.Close()
            provider := newHarnessMessageProvider863()
            s := newTestServer()
            s.harness = harness.NewManager()
            if err := s.harness.Configure(config.HarnessConfig{Enabled: true, SocketPath: socketPath, WALDir: t.TempDir(), RetryBackoff: time.Millisecond}); err != nil {
                t.Fatal(err)
            }
            t.Cleanup(s.harness.Close)
            ctx, cancel := context.WithCancel(harnessWithStart(context.Background(), time.Now()))
            httpReq := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
            ctx = middleware.WithRequestLogContext(httpReq.WithContext(ctx), middleware.InitRequestLog(httpReq)).Context()
            req := &adapter.AnthropicRequest{Model: "test-model", MaxTokens: 16, Stream: true}
            go func() {
                provider.events <- adapter.AnthropicStreamEvent{Type: "message_start", Message: &adapter.AnthropicResponse{Usage: adapter.AnthropicUsage{InputTokens: test.input, CacheReadInputTokens: test.cached}}}
                provider.events <- adapter.AnthropicStreamEvent{Type: "message_delta", Usage: &adapter.AnthropicUsage{OutputTokens: test.output}}
                if test.stop {
                    provider.events <- adapter.AnthropicStreamEvent{Type: "message_stop"}
                }
                if test.cancel {
                    cancel()
                }
                close(provider.events)
            }()
            s.handleStreamAnthropicMessages(ctx, httptest.NewRecorder(), provider, req)
            select {
            case event := <-events:
                if event.Abort != test.wantAbort || event.Error != test.wantError {
                    t.Fatalf("wrong terminal event: %#v", event)
                }
                if event.RawTokens != int64(test.input+test.cached+test.output) || event.CachedTokens != int64(test.cached) || event.MeteredTokens != int64(test.input+test.output) {
                    t.Fatalf("wrong terminal usage: %#v", event)
                }
            case <-time.After(time.Second):
                t.Fatal("Anthropic stream did not emit terminal post_llm event")
            }
        })
    }
}

