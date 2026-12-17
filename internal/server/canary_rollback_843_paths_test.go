package server

import (
    "context"
    "encoding/json"
    "errors"
    "fmt"
    "net/http"
    "net/http/httptest"
    "strings"
    "sync"
    "sync/atomic"
    "testing"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/adapter"
    "github.com/fusion-gateway/fusion-gateway/internal/cache"
    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/middleware"
    "github.com/fusion-gateway/fusion-gateway/internal/router"
    "github.com/fusion-gateway/fusion-gateway/internal/tokenizer"
)

func Test843_CacheHitsAndCloudFallbackDoNotOverwriteGenerationEvidence(t *testing.T) {
    t.Run("exact cache hit", func(t *testing.T) {
        s := newTestServerR2()
        defer s.cache.Close()
        canary843ConfigurePaths(s)
        provider := &mockProvider{name: "fusion-mlx", healthy: true}
        req := canary843Request(false)
        key := cache.ComputeCacheKey(req.Model, req.Messages, req.Temperature, req.MaxTokens, req.TopP,
            "tenant", "test", "tools", req.Tools, "tool_choice", req.ToolChoice, "stop", req.Stop,
            "canary", canaryCacheIdentity(canary843Decision("coder")))
        s.cache.Set(key, []byte(`{"id":"cached-843","model":"qwen","choices":[{"index":0,"message":{"role":"assistant","content":"cached"},"finish_reason":"stop"}]}`))
        s.handleNonStreamChat(context.Background(), httptest.NewRecorder(), provider, req, canary843Decision("coder"), tokenizer.TokenBudget{}, time.Now(), "test")
        if status := s.router.CanaryRollback().Status(); len(status) != 0 {
            t.Fatalf("exact cache hit became generation evidence: %+v", status)
        }
    })
    t.Run("semantic cache hit", func(t *testing.T) {
        s, selected := newSemanticTestServer(t, testEmbedFn)
        canary843ConfigurePaths(s)
        req := semanticChatRequest()
        key := s.semanticCachePrompt(req)
        s.semanticCache.Store(key.Payload, key.SystemHash, req.Model, mustMarshal(t, &adapter.ChatResponse{
            ID: "semantic-843", Model: req.Model,
            Choices: []adapter.ChatChoice{{Index: 0, Message: adapter.ChatMessage{Role: "assistant", Content: "cached"}, FinishReason: "stop"}},
        }))
        rec := httptest.NewRecorder()
        // #843: a canary generation must never be served from the semantic
        // cache (fail-closed isolation) even when an entry exists.
        s.handleNonStreamChat(context.Background(), rec, selected, req, canary843Decision("coder"), tokenizer.TokenBudget{}, time.Now(), "test")
        if got := rec.Header().Get("X-Semantic-Cache"); got == "HIT" {
            t.Fatalf("canary decision served from semantic cache")
        }
        // The isolation skip must not disable the semantic cache for plain
        // decisions: a stable-traffic hit records no generation evidence.
        rec2 := httptest.NewRecorder()
        plainDecision := &router.RouteDecision{Backend: router.LocalBackend, Reason: "rule_local"}
        s.handleNonStreamChat(context.Background(), rec2, selected, req, plainDecision, tokenizer.TokenBudget{}, time.Now(), "test")
        if got := rec2.Header().Get("X-Semantic-Cache"); got != "HIT" {
            t.Fatalf("plain decision missed semantic cache: X-Semantic-Cache=%q body=%s", got, rec2.Body.String())
        }
        if status := s.router.CanaryRollback().Status(); len(status) != 1 {
            t.Fatalf("unexpected evidence after canary miss + plain hit: %+v", status)
        }
    })
    t.Run("cloud fallback", func(t *testing.T) {
        s, _, cloud, _ := newOverflowTestServer(t)
        canary843ConfigurePaths(s)
        s.handleNonStreamChat(context.Background(), httptest.NewRecorder(), s.mustProvider(t, "fusion-mlx"), canary843Request(false), canary843Decision("coder"), tokenizer.TokenBudget{}, time.Now(), "test")
        if cloud.calls.Load() != 1 {
            t.Fatalf("cloud fallback calls = %d, want 1", cloud.calls.Load())
        }
        status := s.router.CanaryRollback().Status()
        if len(status) != 1 || status[0].Canary.Samples != 1 || status[0].Canary.Errors != 1 {
            t.Fatalf("cloud success overwrote selected canary failure: %+v", status)
        }
    })
}

func Test843_CoalescedLeaderRecordsExactlyOnceAndWaitersDoNot(t *testing.T) {
    s := newTestServerR2()
    defer s.cache.Close()
    s.cfg.Config.Routing.CanaryRollback = config.CanaryRollbackConfig{
        Enabled: true,
        DryRun: false,
        ErrorRateThreshold: 0.10,
        TimeoutRateThreshold: 0.05,
        WindowSeconds: 60,
        CooldownSeconds: 300,
        WarmupSeconds: -1,
        MinimumSamples: 1,
        StableMinimumSamples: 1,
        Roles: []string{"coder"},
    }
    s.router.CanaryRollback().UpdateConfig(s.cfg.Config.Routing.CanaryRollback)
    provider := &countingProvider{
        mockProvider: mockProvider{
            name: "fusion-mlx",
            healthy: true,
            chatResp: &adapter.ChatResponse{
                ID: "chatcmpl-843-coalesced",
                Model: "qwen",
                Choices: []adapter.ChatChoice{{
                    Index: 0,
                    Message: adapter.ChatMessage{Role: "assistant", Content: "ok"},
                    FinishReason: "stop",
                }},
            },
        },
        delay: 25 * time.Millisecond,
    }
    s.pool.Register("fusion-mlx", provider, config.BackendConfig{
        Type: "fusion-mlx", BaseURL: "http://localhost:0", Enabled: true,
    })
    selected, ok := s.pool.Get("fusion-mlx")
    if !ok {
        t.Fatal("fusion-mlx provider not registered")
    }

    const callers = 8
    start := make(chan struct{})
    var wg sync.WaitGroup
    for range callers {
        wg.Add(1)
        go func() {
            defer wg.Done()
            <-start
            rec := httptest.NewRecorder()
            s.handleNonStreamChat(context.Background(), rec, selected, canary843Request(false), canary843Decision("coder"), tokenizer.TokenBudget{}, time.Now(), "test")
        }()
    }
    close(start)
    wg.Wait()

    if got := provider.calls.Load(); got != 1 {
        t.Fatalf("upstream calls = %d, want 1", got)
    }
    status := s.router.CanaryRollback().Status()
    if len(status) != 1 {
        t.Fatalf("role states = %d, want 1", len(status))
    }
    if got := status[0].Canary.Samples; got != 1 {
        t.Fatalf("canary generation samples = %d, want exactly one leader sample and no waiter samples", got)
    }
}

type canary843IdentityRoleKey struct{}

type canary843IdentityProvider struct {
    mockProvider
    calls atomic.Int64
    delay time.Duration
}

func (p *canary843IdentityProvider) Chat(ctx context.Context, req *adapter.ChatRequest) (*adapter.ChatResponse, error) {
    p.calls.Add(1)
    if p.delay > 0 {
        select {
        case <-time.After(p.delay):
        case <-ctx.Done():
            return nil, ctx.Err()
        }
    }
    role, _ := ctx.Value(canary843IdentityRoleKey{}).(string)
    content := "role=" + role
    if req.Adapters != nil {
        if adapterID, ok := req.Adapters.(string); ok && adapterID != "" {
            content = "adapter=" + adapterID
        }
    }
    return &adapter.ChatResponse{ID: content, Model: req.Model, Choices: []adapter.ChatChoice{{Index: 0, Message: adapter.ChatMessage{Role: "assistant", Content: content}, FinishReason: "stop"}}}, nil
}

func canary843ResponseContent(t *testing.T, rec *httptest.ResponseRecorder) string {
    t.Helper()
    var response struct {
        Choices []struct {
            Message struct {
                Content string `json:"content"`
            } `json:"message"`
        } `json:"choices"`
    }
    if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
        t.Fatalf("decode response: %v body=%s", err, rec.Body.String())
    }
    if len(response.Choices) != 1 {
        t.Fatalf("response choices = %d", len(response.Choices))
    }
    return response.Choices[0].Message.Content
}

func Test843_ControlledCacheAndCoalescerIsolateGenerationIdentity(t *testing.T) {
    t.Run("concurrent roles", func(t *testing.T) {
        s := newTestServerR2()
        defer s.cache.Close()
        canary843ConfigurePaths(s)
        provider := &canary843IdentityProvider{delay: 100 * time.Millisecond}
        start := make(chan struct{})
        records := make([]*httptest.ResponseRecorder, 2)
        var wg sync.WaitGroup
        for i, role := range []string{"coder", "reviewer"} {
            records[i] = httptest.NewRecorder()
            wg.Add(1)
            go func(i int, role string) {
                defer wg.Done()
                <-start
                ctx := context.WithValue(context.Background(), canary843IdentityRoleKey{}, role)
                decision := canary843Decision(role)
                decision.Adapter = ""
                decision.CanaryAdapter = "lora-nightly"
                s.handleNonStreamChat(ctx, records[i], provider, canary843Request(false), decision, tokenizer.TokenBudget{}, time.Now(), "test")
            }(i, role)
        }
        close(start)
        wg.Wait()
        for i, want := range []string{"role=coder", "role=reviewer"} {
            if got := canary843ResponseContent(t, records[i]); got != want {
                t.Fatalf("caller %d received %q, want %q", i, got, want)
            }
        }
        if provider.calls.Load() != 2 {
            t.Fatalf("independent role generations = %d, want 2", provider.calls.Load())
        }
    })
    t.Run("sequential exact cache", func(t *testing.T) {
        s := newTestServerR2()
        defer s.cache.Close()
        canary843ConfigurePaths(s)
        provider := &canary843IdentityProvider{}
        canary := canary843Decision("coder")
        canaryReq := canary843Request(false)
        canaryReq.Adapters = canary.Adapter
        first := httptest.NewRecorder()
        s.handleNonStreamChat(context.Background(), first, provider, canaryReq, canary, tokenizer.TokenBudget{}, time.Now(), "test")
        stable := canary843Decision("coder")
        stable.Adapter = ""
        stable.CanaryGroup = "stable"
        second := httptest.NewRecorder()
        s.handleNonStreamChat(context.Background(), second, provider, canary843Request(false), stable, tokenizer.TokenBudget{}, time.Now(), "test")
        if got := canary843ResponseContent(t, second); got != "role=" {
            t.Fatalf("stable control received cached canary response %q", got)
        }
        if provider.calls.Load() != 2 {
            t.Fatalf("stable/canary generations = %d, want 2", provider.calls.Load())
        }
    })
    t.Run("sequential semantic cache", func(t *testing.T) {
        s, selected := newSemanticTestServer(t, testEmbedFn)
        canary843ConfigurePaths(s)
        first := httptest.NewRecorder()
        s.handleNonStreamChat(context.Background(), first, selected, semanticChatRequest(), canary843Decision("coder"), tokenizer.TokenBudget{}, time.Now(), "test")
        stable := canary843Decision("coder")
        stable.Adapter = ""
        stable.CanaryGroup = "stable"
        second := httptest.NewRecorder()
        s.handleNonStreamChat(context.Background(), second, selected, semanticChatRequest(), stable, tokenizer.TokenBudget{}, time.Now(), "test")
        if got := second.Header().Get("X-Semantic-Cache"); got == "HIT" {
            t.Fatalf("stable control received semantic canary response: %s", second.Body.String())
        }
    })
}

func canary843ConfigurePaths(s *Server) {
    s.cfg.Config.Routing.CanaryRollback = config.CanaryRollbackConfig{
        Enabled: true,
        DryRun: false,
        ErrorRateThreshold: 0.10,
        TimeoutRateThreshold: 0.05,
        WindowSeconds: 60,
        CooldownSeconds: 300,
        WarmupSeconds: -1,
        MinimumSamples: 1,
        StableMinimumSamples: 1,
        Roles: []string{"coder", "reviewer"},
    }
    s.router.CanaryRollback().UpdateConfig(s.cfg.Config.Routing.CanaryRollback)
}

func canary843RequireIncomplete(t *testing.T, s *Server) {
    t.Helper()
    status := s.router.CanaryRollback().Status()
    if len(status) != 1 {
        t.Fatalf("role states = %d, want one incomplete terminal outcome", len(status))
    }
    if status[0].Canary.Samples != 0 || status[0].Reason != "invalid or incomplete evidence" {
        t.Fatalf("client-gone outcome must be retained as incomplete, got %+v", status[0])
    }
}

func Test843_NonStreamClientCancelRecordsIncompleteEvidence(t *testing.T) {
    s := newTestServerR2()
    defer s.cache.Close()
    canary843ConfigurePaths(s)
    provider := &countingProvider{
        mockProvider: mockProvider{name: "fusion-mlx", healthy: true},
        delay: time.Second,
    }
    s.pool.Register("fusion-mlx", provider, config.BackendConfig{Type: "fusion-mlx", Enabled: true})
    selected, _ := s.pool.Get("fusion-mlx")
    ctx, cancel := context.WithCancel(context.Background())
    cancel()
    s.handleNonStreamChat(ctx, httptest.NewRecorder(), selected, canary843Request(false), canary843Decision("coder"), tokenizer.TokenBudget{}, time.Now(), "test")
    canary843RequireIncomplete(t, s)
}

func Test843_StreamClientGoneRecordsIncompleteEvidence(t *testing.T) {
    t.Run("establish cancel", func(t *testing.T) {
        s := newTestServer()
        canary843ConfigurePaths(s)
        provider := &mockProvider{name: "fusion-mlx", healthy: true, streamErr: errors.New("connect failed")}
        ctx, cancel := context.WithCancel(context.Background())
        cancel()
        s.handleStreamChat(ctx, httptest.NewRecorder(), provider, canary843Request(true), canary843Decision("coder"), tokenizer.TokenBudget{}, time.Now())
        canary843RequireIncomplete(t, s)
    })
    t.Run("write failure", func(t *testing.T) {
        s := newTestServer()
        canary843ConfigurePaths(s)
        ch := make(chan adapter.StreamChunk, 1)
        ch <- adapter.StreamChunk{Model: "qwen", Choices: []adapter.ChoiceDelta{{Index: 0, Delta: map[string]string{"content": "partial"}}}}
        close(ch)
        provider := &mockProvider{name: "fusion-mlx", healthy: true, streamCh: ch}
        s.handleStreamChat(context.Background(), &failingResponseWriter{}, provider, canary843Request(true), canary843Decision("coder"), tokenizer.TokenBudget{}, time.Now())
        canary843RequireIncomplete(t, s)
    })
}

func Test843_ResumableStreamUsesUpstreamTerminalNotClientDelivery(t *testing.T) {
    tests := []struct {
        name string
        chunks []adapter.StreamChunk
        disconnect bool
        wantSamples int
        wantErrors int
    }{
        {
            name: "upstream done after client disconnect",
            chunks: []adapter.StreamChunk{
                {Model: "qwen", Choices: []adapter.ChoiceDelta{{Index: 0, Delta: map[string]string{"content": "ok"}}}},
                {Raw: []byte("[DONE]")},
            },
            disconnect: true,
            wantSamples: 1,
        },
        {
            name: "upstream close without done",
            chunks: []adapter.StreamChunk{{Model: "qwen", Choices: []adapter.ChoiceDelta{{Index: 0, Delta: map[string]string{"content": "partial"}}}}},
            wantSamples: 1,
            wantErrors: 1,
        },
    }
    for _, tc := range tests {
        t.Run(tc.name, func(t *testing.T) {
            s := newResumableTestServer(t)
            canary843ConfigurePaths(s)
            provider := &ctxAwareStreamProvider{name: "fusion-mlx", chunks: tc.chunks}
            ctx := middleware.InjectRequestID(context.Background(), "canary-843-resume")
            var w http.ResponseWriter = httptest.NewRecorder()
            if tc.disconnect {
                w = &failingResponseWriter{}
            }
            s.handleStreamChat(ctx, w, provider, canary843Request(true), canary843Decision("coder"), tokenizer.TokenBudget{}, time.Now())
            status := s.router.CanaryRollback().Status()
            if len(status) != 1 {
                t.Fatalf("role states = %d, want 1", len(status))
            }
            if status[0].Canary.Samples != tc.wantSamples || status[0].Canary.Errors != tc.wantErrors {
                t.Fatalf("wrong upstream terminal evidence: %+v", status[0].Canary)
            }
        })
    }
}

func Test843_ResumableStreamPreservesCanaryAttributionOnDetachedContext(t *testing.T) {
    s := newResumableTestServer(t)
    canary843ConfigurePaths(s)
    provider := &ctxAwareStreamProvider{name: "fusion-mlx", chunks: []adapter.StreamChunk{{Raw: []byte("[DONE]")}}}
    decision := canary843Decision("coder")
    ctx := middleware.InjectRequestID(context.Background(), "canary-843-resume-headers")
    ctx = canaryDecisionContext(ctx, decision)
    s.handleStreamChat(ctx, httptest.NewRecorder(), provider, canary843Request(true), decision, tokenizer.TokenBudget{}, time.Now())
    provider.mu.Lock()
    upstreamCtx := provider.sawCtx
    provider.mu.Unlock()
    if upstreamCtx == nil {
        t.Fatal("resumable provider did not receive detached context")
    }
    upstreamReq := httptest.NewRequest(http.MethodPost, "http://upstream/v1/chat/completions", nil)
    adapter.InjectFusionHeaders(upstreamCtx, upstreamReq)
    if got := upstreamReq.Header.Get("X-Fusion-Adapter-Id"); got != "lora-nightly" {
        t.Fatalf("detached upstream adapter = %q, want lora-nightly", got)
    }
    if got := upstreamReq.Header.Get("X-Fusion-Canary-Group"); got != "canary" {
        t.Fatalf("detached upstream canary group = %q, want canary", got)
    }
}

type canary843NativeProvider struct {
    events []adapter.AnthropicStreamEvent
    err error
}

func (p *canary843NativeProvider) Messages(context.Context, *adapter.AnthropicRequest) (*adapter.AnthropicResponse, error) {
    return nil, p.err
}

func (p *canary843NativeProvider) StreamMessages(context.Context, *adapter.AnthropicRequest) (<-chan adapter.AnthropicStreamEvent, error) {
    if p.err != nil {
        return nil, p.err
    }
    ch := make(chan adapter.AnthropicStreamEvent, len(p.events))
    for _, event := range p.events {
        ch <- event
    }
    close(ch)
    return ch, nil
}

func Test843_NativeAnthropicTerminalOutcomesReachRoleController(t *testing.T) {
    tests := []struct {
        name string
        stream bool
        events []adapter.AnthropicStreamEvent
        err error
        cancel bool
        failWriter bool
        wantSamples int
        wantErrors int
        wantIncomplete bool
    }{
        {
            name: "nonstream upstream message stop",
            events: []adapter.AnthropicStreamEvent{
                {Type: "message_start", Message: &adapter.AnthropicResponse{ID: "msg-843", Model: "qwen"}},
                {Type: "message_stop"},
            },
            wantSamples: 1,
        },
        {
            name: "nonstream close without upstream message stop",
            events: []adapter.AnthropicStreamEvent{{Type: "message_start", Message: &adapter.AnthropicResponse{ID: "msg-843", Model: "qwen"}}},
            wantSamples: 1,
            wantErrors: 1,
        },
        {
            name: "nonstream client cancellation",
            cancel: true,
            wantIncomplete: true,
        },
        {
            name: "stream client cancellation",
            stream: true,
            cancel: true,
            events: []adapter.AnthropicStreamEvent{{Type: "message_start", Message: &adapter.AnthropicResponse{ID: "msg-843", Model: "qwen"}}},
            wantIncomplete: true,
        },
        {
            name: "stream client write failure",
            stream: true,
            failWriter: true,
            events: []adapter.AnthropicStreamEvent{{Type: "message_start", Message: &adapter.AnthropicResponse{ID: "msg-843", Model: "qwen"}}},
            wantIncomplete: true,
        },
        {
            name: "stream upstream message stop",
            stream: true,
            events: []adapter.AnthropicStreamEvent{{Type: "message_stop"}},
            wantSamples: 1,
        },
        {
            name: "stream close without upstream message stop",
            stream: true,
            events: []adapter.AnthropicStreamEvent{{Type: "message_start", Message: &adapter.AnthropicResponse{ID: "msg-843", Model: "qwen"}}},
            wantSamples: 1,
            wantErrors: 1,
        },
        {
            name: "stream establish error",
            stream: true,
            err: errors.New("upstream connect failed"),
            wantSamples: 1,
            wantErrors: 1,
        },
    }
    for _, tc := range tests {
        t.Run(tc.name, func(t *testing.T) {
            s := newTestServer()
            canary843ConfigurePaths(s)
            decision := canary843Decision("coder")
            ctx := withCanaryRouteDecision(context.Background(), decision)
            if tc.cancel {
                canceled, cancel := context.WithCancel(ctx)
                cancel()
                ctx = canceled
            }
            provider := &canary843NativeProvider{events: tc.events, err: tc.err}
            req := &adapter.AnthropicRequest{Model: "qwen", MaxTokens: 32, Stream: tc.stream}
            var rec http.ResponseWriter = httptest.NewRecorder()
            if tc.failWriter {
                rec = &failingResponseWriter{}
            }
            if tc.stream {
                s.handleStreamAnthropicMessages(ctx, rec, provider, req)
            } else {
                s.handleNonStreamAnthropicMessages(ctx, rec, provider, req)
            }
            status := s.router.CanaryRollback().Status()
            if len(status) != 1 {
                t.Fatalf("role states = %d, want 1", len(status))
            }
            if tc.wantIncomplete {
                if status[0].Canary.Samples != 0 || status[0].Reason != "invalid or incomplete evidence" {
                    t.Fatalf("client-gone native outcome became settled evidence: %+v", status[0])
                }
                return
            }
            if status[0].Canary.Samples != tc.wantSamples || status[0].Canary.Errors != tc.wantErrors {
                t.Fatalf("wrong native terminal evidence: %+v", status[0].Canary)
            }
        })
    }
}

func Test843_AnthropicRoleHeaderReachesOpenAIBridgeOutcome(t *testing.T) {
    s := newTestServer()
    canary843ConfigurePaths(s)
    s.cfg.Config.Routing.Canary.Enabled = true
    s.cfg.Config.Routing.Mode = "local"
    s.router.SetLocalReady(true)
    s.router.SetLocalModels(func() map[string]bool { return map[string]bool{"qwen": true} })
    if err := s.router.Canary().Register("qwen", "lora-nightly", 1, true); err != nil {
        t.Fatal(err)
    }
    provider := &mockProvider{
        name: "fusion-mlx",
        healthy: true,
        chatResp: &adapter.ChatResponse{
            ID: "chatcmpl-843-bridge",
            Model: "qwen",
            Choices: []adapter.ChatChoice{{Index: 0, Message: adapter.ChatMessage{Role: "assistant", Content: "ok"}, FinishReason: "stop"}},
        },
    }
    s.pool.Register("fusion-mlx", provider, config.BackendConfig{Type: "fusion-mlx", Enabled: true})
    body := `{"model":"qwen","messages":[{"role":"user","content":"hello"}],"stream":false,"max_tokens":32}`
    req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
    req = req.WithContext(config.WithSnapshot(req.Context(), s.cfg))
    req.Header.Set("X-Agent-Role", "coder")
    rec := httptest.NewRecorder()
    s.handleAnthropicMessages(rec, req)
    if rec.Code != http.StatusOK {
        t.Fatalf("bridge response status = %d, body = %s", rec.Code, rec.Body.String())
    }
    status := s.router.CanaryRollback().Status()
    if len(status) != 1 || status[0].Role != "coder" || status[0].Canary.Samples != 1 || status[0].Canary.Errors != 0 {
        t.Fatalf("X-Agent-Role did not reach bridge terminal outcome: %+v", status)
    }
}

func Test843_LegacyCompletionsRoleHeaderReachesCanaryOutcome(t *testing.T) {
    s := newTestServer()
    canary843ConfigurePaths(s)
    s.cfg.Config.Routing.Canary.Enabled = true
    s.cfg.Config.Routing.Mode = "local"
    s.router.SetLocalReady(true)
    s.router.SetLocalModels(func() map[string]bool { return map[string]bool{"qwen": true} })
    if err := s.router.Canary().Register("qwen", "lora-nightly", 1, true); err != nil {
        t.Fatal(err)
    }
    provider := &mockProvider{
        name: "fusion-mlx",
        healthy: true,
        chatResp: &adapter.ChatResponse{
            ID: "chatcmpl-843-legacy",
            Model: "qwen",
            Choices: []adapter.ChatChoice{{Index: 0, Message: adapter.ChatMessage{Role: "assistant", Content: "ok"}, FinishReason: "stop"}},
        },
    }
    s.pool.Register("fusion-mlx", provider, config.BackendConfig{Type: "fusion-mlx", Enabled: true})
    req := httptest.NewRequest(http.MethodPost, "/v1/completions", strings.NewReader(`{"model":"qwen","prompt":"hello","stream":false,"max_tokens":32}`))
    req = req.WithContext(config.WithSnapshot(req.Context(), s.cfg))
    req.Header.Set("X-Agent-Role", "coder")
    rec := httptest.NewRecorder()
    s.handleCompletions(rec, req)
    if rec.Code != http.StatusOK {
        t.Fatalf("legacy response status = %d, body = %s", rec.Code, rec.Body.String())
    }
    status := s.router.CanaryRollback().Status()
    if len(status) != 1 || status[0].Role != "coder" || status[0].Canary.Samples != 1 || status[0].Canary.Errors != 0 {
        t.Fatalf("X-Agent-Role did not reach legacy terminal outcome: %+v", status)
    }
}

func Test843_AnthropicRoleHeaderReachesNativeCanaryOutcome(t *testing.T) {
    upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        w.Header().Set("Content-Type", "text/event-stream")
        fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg-843\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[],\"model\":\"qwen\"}}\n\n")
        fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
    }))
    defer upstream.Close()
    s := newTestServer()
    canary843ConfigurePaths(s)
    s.cfg.Config.Routing.Canary.Enabled = true
    s.cfg.Config.Routing.Mode = "local"
    s.router.SetLocalReady(true)
    s.router.SetLocalModels(func() map[string]bool { return map[string]bool{"qwen": true} })
    if err := s.router.Canary().Register("qwen", "lora-nightly", 1, true); err != nil {
        t.Fatal(err)
    }
    provider := adapter.NewFusionMLXProvider(config.BackendConfig{Type: "fusion-mlx", BaseURL: upstream.URL, Enabled: true}, s.cfg.Config.Routing)
    s.pool.Register("fusion-mlx", provider, config.BackendConfig{Type: "fusion-mlx", BaseURL: upstream.URL, Enabled: true})
    body := `{"model":"qwen","messages":[{"role":"user","content":"hello"}],"stream":false,"max_tokens":32}`
    req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
    req = req.WithContext(config.WithSnapshot(req.Context(), s.cfg))
    req.Header.Set("X-Agent-Role", "coder")
    rec := httptest.NewRecorder()
    s.handleAnthropicMessages(rec, req)
    if rec.Code != http.StatusOK {
        t.Fatalf("native response status = %d, body = %s", rec.Code, rec.Body.String())
    }
    var response adapter.AnthropicResponse
    if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
        t.Fatalf("invalid native response: %v", err)
    }
    status := s.router.CanaryRollback().Status()
    if len(status) != 1 || status[0].Role != "coder" || status[0].Canary.Samples != 1 {
        t.Fatalf("X-Agent-Role did not reach native terminal outcome: %+v", status)
    }
}
