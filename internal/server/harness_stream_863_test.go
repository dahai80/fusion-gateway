package server

import (
    "context"
    "errors"
    "net/http/httptest"
    "testing"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/adapter"
    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/harness"
    "github.com/fusion-gateway/fusion-gateway/internal/middleware"
    "github.com/fusion-gateway/fusion-gateway/internal/router"
    "github.com/fusion-gateway/fusion-gateway/internal/tokenizer"
)

type harnessCancelProvider863 struct {
    started chan struct{}
    chunks chan adapter.StreamChunk
    err    error
}

func (p *harnessCancelProvider863) Name() string { return "fusion-mlx" }
func (p *harnessCancelProvider863) HealthCheck(context.Context) error { return nil }
func (p *harnessCancelProvider863) Chat(context.Context, *adapter.ChatRequest) (*adapter.ChatResponse, error) {
    return nil, p.err
}
func (p *harnessCancelProvider863) StreamChat(context.Context, *adapter.ChatRequest) (<-chan adapter.StreamChunk, error) {
    if p.err != nil {
        return nil, p.err
    }
    close(p.started)
    return p.chunks, nil
}
func (p *harnessCancelProvider863) Embedding(context.Context, *adapter.EmbeddingRequest) (*adapter.EmbeddingResponse, error) {
    return nil, nil
}
func (p *harnessCancelProvider863) Rerank(context.Context, *adapter.RerankRequest) (*adapter.RerankResponse, error) {
    return nil, nil
}
func (p *harnessCancelProvider863) ListModels(context.Context) ([]adapter.ModelInfo, error) {
    return nil, nil
}

func Test863OpenAIProviderFailureEmitsPost(t *testing.T) {
    for _, stream := range []bool{false, true} {
        t.Run(map[bool]string{false: "nonstream", true: "stream"}[stream], func(t *testing.T) {
            socketPath := shortServerSocket863(t)
            events := make(chan harness.PostLLMEvent, 1)
            listener := startHarnessPostPeer863(t, socketPath, events)
            defer listener.Close()
            provider := &harnessCancelProvider863{started: make(chan struct{}), chunks: make(chan adapter.StreamChunk), err: errors.New("upstream unavailable")}
            s := newTestServer()
            s.harness = harness.NewManager()
            if err := s.harness.Configure(config.HarnessConfig{Enabled: true, SocketPath: socketPath, WALDir: t.TempDir(), RetryBackoff: time.Millisecond}); err != nil {
                t.Fatal(err)
            }
            t.Cleanup(s.harness.Close)
            req := &adapter.ChatRequest{Model: "test-model", Stream: stream}
            decision := &router.RouteDecision{Backend: router.LocalBackend}
            budget := tokenizer.TokenBudget{InputTokens: 4}
            if stream {
                s.handleStreamChat(harnessWithStart(context.Background(), time.Now()), httptest.NewRecorder(), provider, req, decision, budget, time.Now())
            } else {
                s.handleNonStreamChat(harnessWithStart(context.Background(), time.Now()), httptest.NewRecorder(), provider, req, decision, budget, time.Now(), "anonymous")
            }
            select {
            case event := <-events:
                if event.Abort || event.Error != "upstream_error" || event.RawTokens != 4 {
                    t.Fatalf("wrong provider failure event: %#v", event)
                }
            case <-time.After(time.Second):
                t.Fatal("provider failure did not emit post_llm event")
            }
        })
    }
}

func Test863CanceledNonStreamEmitsAbort(t *testing.T) {
    socketPath := shortServerSocket863(t)
    events := make(chan harness.PostLLMEvent, 1)
    listener := startHarnessPostPeer863(t, socketPath, events)
    defer listener.Close()
    provider := &harnessCancelProvider863{started: make(chan struct{}), chunks: make(chan adapter.StreamChunk), err: context.Canceled}
    s := newTestServer()
    s.harness = harness.NewManager()
    if err := s.harness.Configure(config.HarnessConfig{Enabled: true, SocketPath: socketPath, WALDir: t.TempDir(), RetryBackoff: time.Millisecond}); err != nil {
        t.Fatal(err)
    }
    t.Cleanup(s.harness.Close)
    ctx, cancel := context.WithCancel(harnessWithStart(context.Background(), time.Now()))
    cancel()
    req := &adapter.ChatRequest{Model: "test-model"}
    s.handleNonStreamChat(ctx, httptest.NewRecorder(), provider, req, &router.RouteDecision{Backend: router.LocalBackend}, tokenizer.TokenBudget{InputTokens: 4}, time.Now(), "anonymous")
    select {
    case event := <-events:
        if !event.Abort || event.Error != "client_canceled" {
            t.Fatalf("wrong nonstream cancellation event: %#v", event)
        }
    case <-time.After(time.Second):
        t.Fatal("canceled nonstream request did not emit post_llm event")
    }
}

func Test863TruncatedStreamEmitsError(t *testing.T) {
    socketPath := shortServerSocket863(t)
    events := make(chan harness.PostLLMEvent, 1)
    listener := startHarnessPostPeer863(t, socketPath, events)
    defer listener.Close()
    provider := &mockProvider{name: "fusion-mlx", healthy: true, streamCh: make(chan adapter.StreamChunk, 1)}
    provider.streamCh <- adapter.StreamChunk{ID: "chunk-1", Raw: []byte("data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\n")}
    close(provider.streamCh)
    s := newTestServerWithProvider("fusion-mlx", provider)
    s.router.SetLocalReady(true)
    s.harness = harness.NewManager()
    if err := s.harness.Configure(config.HarnessConfig{Enabled: true, SocketPath: socketPath, WALDir: t.TempDir(), RetryBackoff: time.Millisecond}); err != nil {
        t.Fatal(err)
    }
    t.Cleanup(s.harness.Close)
    req := &adapter.ChatRequest{Model: "test-model", Stream: true}
    s.handleStreamChat(harnessWithStart(context.Background(), time.Now()), httptest.NewRecorder(), provider, req, &router.RouteDecision{Backend: router.LocalBackend}, tokenizer.TokenBudget{InputTokens: 4}, time.Now())
    select {
    case event := <-events:
        if event.Abort || event.Error != "incomplete" {
            t.Fatalf("truncated stream was reported as success: %#v", event)
        }
    case <-time.After(time.Second):
        t.Fatal("truncated stream did not emit terminal post_llm event")
    }
}

func Test863ResumableEstablishFailureEmitsPost(t *testing.T) {
    socketPath := shortServerSocket863(t)
    events := make(chan harness.PostLLMEvent, 1)
    listener := startHarnessPostPeer863(t, socketPath, events)
    defer listener.Close()
    s := newResumableTestServer(t)
    provider := &harnessCancelProvider863{started: make(chan struct{}), chunks: make(chan adapter.StreamChunk), err: errors.New("upstream unavailable")}
    s.pool.Register("fusion-mlx", provider, config.BackendConfig{Type: "fusion-mlx", Enabled: true})
    s.harness = harness.NewManager()
    if err := s.harness.Configure(config.HarnessConfig{Enabled: true, SocketPath: socketPath, WALDir: t.TempDir(), RetryBackoff: time.Millisecond}); err != nil {
        t.Fatal(err)
    }
    t.Cleanup(s.harness.Close)
    ctx := middleware.InjectRequestID(harnessWithStart(context.Background(), time.Now()), "resume-establish-failure")
    s.handleStreamChatResumable(ctx, httptest.NewRecorder(), provider, &adapter.ChatRequest{Model: "test-model", Stream: true}, &router.RouteDecision{Backend: router.LocalBackend}, tokenizer.TokenBudget{InputTokens: 4}, time.Now())
    select {
    case event := <-events:
        if event.Abort || event.Error != "upstream_error" || event.RawTokens != 4 {
            t.Fatalf("wrong resumable establish event: %#v", event)
        }
    case <-time.After(time.Second):
        t.Fatal("resumable establish failure did not emit post_llm event")
    }
}

func Test863SlotFullWithoutCloudEmitsLocalFailure(t *testing.T) {
    for _, stream := range []bool{false, true} {
        t.Run(map[bool]string{false: "nonstream", true: "stream"}[stream], func(t *testing.T) {
            socketPath := shortServerSocket863(t)
            events := make(chan harness.PostLLMEvent, 1)
            listener := startHarnessPostPeer863(t, socketPath, events)
            defer listener.Close()
            s := newTestServer()
            s.harness = harness.NewManager()
            if err := s.harness.Configure(config.HarnessConfig{Enabled: true, SocketPath: socketPath, WALDir: t.TempDir(), RetryBackoff: time.Millisecond}); err != nil {
                t.Fatal(err)
            }
            t.Cleanup(s.harness.Close)
            provider := &harnessCancelProvider863{started: make(chan struct{}), chunks: make(chan adapter.StreamChunk), err: adapter.ErrLocalSlotFull}
            req := &adapter.ChatRequest{Model: "test-model", Stream: stream}
            decision := &router.RouteDecision{Backend: router.LocalBackend}
            ctx := harnessWithStart(context.Background(), time.Now())
            if stream {
                s.handleStreamChat(ctx, httptest.NewRecorder(), provider, req, decision, tokenizer.TokenBudget{InputTokens: 4}, time.Now())
            } else {
                s.handleNonStreamChat(ctx, httptest.NewRecorder(), provider, req, decision, tokenizer.TokenBudget{InputTokens: 4}, time.Now(), "anonymous")
            }
            select {
            case event := <-events:
                if event.Abort || event.Error != "upstream_error" || event.RawTokens != 4 {
                    t.Fatalf("slot-full local failure missing: %#v", event)
                }
            case <-time.After(time.Second):
                t.Fatal("slot-full no-cloud path did not emit local failure")
            }
        })
    }
}

func Test863OverflowCostCeilingEmitsLocalFailure(t *testing.T) {
    for _, stream := range []bool{false, true} {
        t.Run(map[bool]string{false: "nonstream", true: "stream"}[stream], func(t *testing.T) {
            socketPath := shortServerSocket863(t)
            events := make(chan harness.PostLLMEvent, 1)
            listener := startHarnessPostPeer863(t, socketPath, events)
            defer listener.Close()
            s := newTestServer()
            s.harness = harness.NewManager()
            if err := s.harness.Configure(config.HarnessConfig{Enabled: true, SocketPath: socketPath, WALDir: t.TempDir(), RetryBackoff: time.Millisecond}); err != nil {
                t.Fatal(err)
            }
            t.Cleanup(s.harness.Close)
            s.cfg.Config.Routing.Fallback.Overflow.Enabled = true
            s.cfg.Config.Routing.Fallback.Overflow.CostCeiling = 0.01
            s.overflow.chargeOverflow(time.Now(), 0.02)
            provider := &harnessCancelProvider863{started: make(chan struct{}), chunks: make(chan adapter.StreamChunk), err: errors.New("local failed")}
            req := &adapter.ChatRequest{Model: "test-model", Stream: stream}
            decision := &router.RouteDecision{Backend: router.LocalBackend}
            ctx := harnessWithStart(context.Background(), time.Now())
            if stream {
                s.handleStreamChat(ctx, httptest.NewRecorder(), provider, req, decision, tokenizer.TokenBudget{InputTokens: 4}, time.Now())
            } else {
                s.handleNonStreamChat(ctx, httptest.NewRecorder(), provider, req, decision, tokenizer.TokenBudget{InputTokens: 4}, time.Now(), "anonymous")
            }
            select {
            case event := <-events:
                if event.Abort || event.Error != "upstream_error" || event.RawTokens != 4 {
                    t.Fatalf("cost-ceiling local failure missing: %#v", event)
                }
            case <-time.After(time.Second):
                t.Fatal("cost-ceiling path did not emit local failure")
            }
        })
    }
}

func Test863StreamPostDoesNotBlockResponse(t *testing.T) {
    socketPath := shortServerSocket863(t)
    provider := &mockProvider{name: "fusion-mlx", healthy: true, streamCh: make(chan adapter.StreamChunk, 1)}
    provider.streamCh <- adapter.StreamChunk{ID: "chunk-1", Raw: []byte("data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":2,\"completion_tokens\":1}}\n\n")}
    close(provider.streamCh)
    s := newTestServerWithProvider("fusion-mlx", provider)
    s.router.SetLocalReady(true)
    s.harness = harness.NewManager()
    if err := s.harness.Configure(config.HarnessConfig{Enabled: true, SocketPath: socketPath, WALDir: t.TempDir(), MaxQueue: 2, MaxRecords: 2}); err != nil {
        t.Fatal(err)
    }
    t.Cleanup(s.harness.Close)
    req := &adapter.ChatRequest{Model: "test-model", Stream: true}
    rec := httptest.NewRecorder()
    start := time.Now()
    s.handleStreamChat(context.Background(), rec, provider, req, &router.RouteDecision{Backend: router.LocalBackend}, tokenizer.TokenBudget{InputTokens: 2}, start)
    if elapsed := time.Since(start); elapsed > 250*time.Millisecond {
        t.Fatalf("dead post_llm peer blocked stream: %s", elapsed)
    }
    if rec.Code != 200 || rec.Body.Len() == 0 {
        t.Fatalf("stream not forwarded: %d %q", rec.Code, rec.Body.String())
    }
}

func Test863CanceledStreamEmitsAbort(t *testing.T) {
    socketPath := shortServerSocket863(t)
    events := make(chan harness.PostLLMEvent, 1)
    listener := startHarnessPostPeer863(t, socketPath, events)
    defer listener.Close()
    provider := &harnessCancelProvider863{started: make(chan struct{}), chunks: make(chan adapter.StreamChunk)}
    s := newTestServer()
    s.pool.Register("fusion-mlx", provider, config.BackendConfig{Type: "fusion-mlx", Enabled: true})
    s.harness = harness.NewManager()
    if err := s.harness.Configure(config.HarnessConfig{Enabled: true, SocketPath: socketPath, WALDir: t.TempDir(), RetryBackoff: time.Millisecond}); err != nil {
        t.Fatal(err)
    }
    t.Cleanup(s.harness.Close)
    ctx, cancel := context.WithCancel(context.Background())
    go func() {
        <-provider.started
        cancel()
    }()
    req := &adapter.ChatRequest{Model: "test-model", Stream: true}
    s.handleStreamChat(ctx, httptest.NewRecorder(), provider, req, &router.RouteDecision{Backend: router.LocalBackend}, tokenizer.TokenBudget{InputTokens: 4}, time.Now())
    select {
    case event := <-events:
        if !event.Abort || event.Error != "client_canceled" || event.RawTokens != 4 {
            t.Fatalf("wrong cancellation event: %#v", event)
        }
    case <-time.After(time.Second):
        t.Fatal("canceled stream did not emit abort post_llm event")
    }
}
