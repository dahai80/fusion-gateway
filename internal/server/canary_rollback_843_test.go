package server

import (
    "context"
    "encoding/json"
    "errors"
    "net/http"
    "net/http/httptest"
    "testing"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/adapter"
    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/router"
    "github.com/fusion-gateway/fusion-gateway/internal/tokenizer"
)

func canary843Server(t *testing.T, provider *mockProvider) (*Server, adapter.Provider) {
    t.Helper()
    s := newTestServer()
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
    s.pool.Register("fusion-mlx", provider, config.BackendConfig{
        Type: "fusion-mlx", BaseURL: "http://localhost:0", Enabled: true,
    })
    selected, ok := s.pool.Get("fusion-mlx")
    if !ok {
        t.Fatal("fusion-mlx provider not registered")
    }
    return s, selected
}

func canary843Decision(role string) *router.RouteDecision {
    return &router.RouteDecision{
        Backend: router.LocalBackend,
        Reason: "canary_sampled",
        Adapter: "lora-nightly",
        CanaryGroup: "canary",
        CanaryGeneration: 1,
        Role: role,
    }
}

func canary843Request(stream bool) *adapter.ChatRequest {
    return &adapter.ChatRequest{
        Model: "qwen",
        Stream: stream,
        Messages: []adapter.ChatMessage{{Role: "user", Content: "hello"}},
    }
}

func Test843_NonStreamTerminalOutcomesReachRoleController(t *testing.T) {
    tests := []struct {
        name string
        provider *mockProvider
        wantErrors int
        wantTimeouts int
    }{
        {
            name: "success",
            provider: &mockProvider{name: "fusion-mlx", healthy: true, chatResp: &adapter.ChatResponse{
                ID: "chatcmpl-843", Model: "qwen",
                Choices: []adapter.ChatChoice{{Index: 0, Message: adapter.ChatMessage{Role: "assistant", Content: "ok"}, FinishReason: "stop"}},
            }},
        },
        {
            name: "upstream error",
            provider: &mockProvider{name: "fusion-mlx", healthy: true, chatErr: errors.New("upstream failed")},
            wantErrors: 1,
        },
        {
            name: "upstream timeout",
            provider: &mockProvider{name: "fusion-mlx", healthy: true, chatErr: context.DeadlineExceeded},
            wantErrors: 1,
            wantTimeouts: 1,
        },
    }
    for _, tc := range tests {
        t.Run(tc.name, func(t *testing.T) {
            s, provider := canary843Server(t, tc.provider)
            rec := httptest.NewRecorder()
            s.handleNonStreamChat(context.Background(), rec, provider, canary843Request(false), canary843Decision("coder"), tokenizer.TokenBudget{}, time.Now(), "test")
            status := s.router.CanaryRollback().Status()
            if len(status) != 1 {
                t.Fatalf("terminal request produced %d role states, want 1", len(status))
            }
            got := status[0]
            if got.Role != "coder" || got.Model != "qwen" || got.Adapter != "lora-nightly" {
                t.Fatalf("wrong outcome attribution: %+v", got)
            }
            if got.Canary.Samples != 1 || got.Canary.Errors != tc.wantErrors || got.Canary.Timeouts != tc.wantTimeouts {
                t.Fatalf("wrong terminal metrics: %+v", got.Canary)
            }
        })
    }
}

func Test843_StableControlHeadersDoNotMountCanaryRevision(t *testing.T) {
    headers := make(chan http.Header, 1)
    upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        if r.URL.Path != "/v1/chat/completions" {
            w.WriteHeader(http.StatusNotFound)
            return
        }
        var body map[string]interface{}
        if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
            t.Error(err)
        }
        if adapters, ok := body["adapters"]; ok && adapters != "" {
            t.Errorf("stable control mounted canary adapter: %#v", adapters)
        }
        headers <- r.Header.Clone()
        w.Header().Set("Content-Type", "application/json")
        _, _ = w.Write([]byte(`{"id":"chatcmpl-843-header","model":"qwen","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
    }))
    defer upstream.Close()
    s := newTestServer()
    s.cfg.Config.Routing.CanaryRollback = config.CanaryRollbackConfig{Enabled: true, WarmupSeconds: -1, MinimumSamples: 1, StableMinimumSamples: 1, Roles: []string{"coder"}}
    s.router.CanaryRollback().UpdateConfig(s.cfg.Config.Routing.CanaryRollback)
    provider := adapter.NewFusionMLXProvider(config.BackendConfig{Type: "fusion-mlx", BaseURL: upstream.URL, Enabled: true}, config.RoutingConfig{})
    decision := canary843Decision("coder")
    decision.Adapter = ""
    decision.CanaryAdapter = "lora-nightly"
    decision.CanaryGroup = "stable"
    rec := httptest.NewRecorder()
    ctx := canaryDecisionContext(context.Background(), decision)
    s.handleNonStreamChat(ctx, rec, provider, canary843Request(false), decision, tokenizer.TokenBudget{}, time.Now(), "test")
    if rec.Code != http.StatusOK {
        t.Fatalf("stable upstream request failed: %d %s", rec.Code, rec.Body.String())
    }
    got := <-headers
    if got.Get("X-Fusion-Adapter-Id") != "lora-nightly" || got.Get("X-Fusion-Canary-Group") != "stable" {
        t.Fatalf("stable control attribution headers missing: %+v", got)
    }
    status := s.router.CanaryRollback().Status()
    if len(status) != 1 || status[0].Stable.Samples != 1 {
        t.Fatalf("stable upstream completion not recorded: %+v", status)
    }
}

func Test843_StableTerminalOutcomeKeepsCanaryRevisionAttribution(t *testing.T) {
    s, provider := canary843Server(t, &mockProvider{name: "fusion-mlx", healthy: true, chatResp: &adapter.ChatResponse{
        ID: "chatcmpl-843-stable", Model: "qwen",
        Choices: []adapter.ChatChoice{{Index: 0, Message: adapter.ChatMessage{Role: "assistant", Content: "ok"}, FinishReason: "stop"}},
    }})
    decision := canary843Decision("coder")
    decision.Adapter = ""
    decision.CanaryAdapter = "lora-nightly"
    decision.CanaryGroup = "stable"
    rec := httptest.NewRecorder()
    s.handleNonStreamChat(context.Background(), rec, provider, canary843Request(false), decision, tokenizer.TokenBudget{}, time.Now(), "test")
    status := s.router.CanaryRollback().Status()
    if len(status) != 1 || status[0].Adapter != "lora-nightly" || status[0].Stable.Samples != 1 || status[0].Canary.Samples != 0 {
        t.Fatalf("stable control lost revision or contaminated canary metrics: %+v", status)
    }
}

func Test843_StreamTerminalOutcomesReachRoleController(t *testing.T) {
    tests := []struct {
        name string
        chunks []adapter.StreamChunk
        wantErrors int
    }{
        {
            name: "clean done",
            chunks: []adapter.StreamChunk{{Raw: json.RawMessage("[DONE]")}},
        },
        {
            name: "incomplete close",
            chunks: []adapter.StreamChunk{{
                Model: "qwen", Choices: []adapter.ChoiceDelta{{Index: 0, Delta: map[string]string{"content": "partial"}}},
            }},
            wantErrors: 1,
        },
    }
    for _, tc := range tests {
        t.Run(tc.name, func(t *testing.T) {
            ch := make(chan adapter.StreamChunk, len(tc.chunks))
            for _, chunk := range tc.chunks {
                ch <- chunk
            }
            close(ch)
            s, provider := canary843Server(t, &mockProvider{name: "fusion-mlx", healthy: true, streamCh: ch})
            rec := httptest.NewRecorder()
            s.handleStreamChat(context.Background(), rec, provider, canary843Request(true), canary843Decision("coder"), tokenizer.TokenBudget{}, time.Now())
            status := s.router.CanaryRollback().Status()
            if len(status) != 1 || status[0].Canary.Samples != 1 || status[0].Canary.Errors != tc.wantErrors {
                t.Fatalf("wrong stream terminal evidence: %+v", status)
            }
        })
    }
}
