package server

import (
    "context"
    "net/http"
    "net/http/httptest"
    "strings"
    "sync"
    "testing"
    "time"

    "github.com/alicebob/miniredis/v2"
    "github.com/fusion-gateway/fusion-gateway/internal/adapter"
    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/hardware"
    "github.com/fusion-gateway/fusion-gateway/internal/middleware"
    "github.com/fusion-gateway/fusion-gateway/internal/router"
    "github.com/fusion-gateway/fusion-gateway/internal/tokenizer"
)

func TestFairLegacyCompletionsUsesSharedLocalAdmission(t *testing.T) {
    cfg := &config.ConfigSnapshot{Config: config.DefaultConfig()}
    cfg.Config.Routing.Mode = "local"
    cfg.Config.Routing.FairQueue.Enabled = true
    cfg.Config.Routing.FairQueue.Mode = "enforced"
    cfg.Config.Routing.FairQueue.Redis.Addr = "127.0.0.1:1"
    cfg.Config.Routing.FairQueue.KeyPrefix = "test:847:legacy"
    engine := router.NewEngine(cfg, hardware.NewCollector(&cfg.Config.Hardware))
    defer engine.Shutdown()
    s := newTestServer()
    s.router = engine
    s.router.SetLocalReady(true)
    s.pool.Register("fusion-mlx", &mockProvider{name: "fusion-mlx", healthy: true, chatResp: &adapter.ChatResponse{Model: "test-model"}}, config.BackendConfig{Type: "fusion-mlx", Enabled: true})
    req := httptest.NewRequest(http.MethodPost, "/v1/completions", strings.NewReader(`{"model":"test-model","prompt":"hello"}`))
    rec := httptest.NewRecorder()
    s.handleCompletions(rec, req)
    if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), router.ErrFairAccountingUnavailable.Error()) {
        t.Fatalf("legacy local completion bypassed fair admission: code=%d body=%s", rec.Code, rec.Body.String())
    }
}

func TestFairNonStreamCloudFallbackSettlesLocalLeaseWithoutCloudOutput(t *testing.T) {
    s := newTestServer()
    local := &mockProvider{name: "fusion-mlx", healthy: true, chatErr: context.DeadlineExceeded}
    cloud := &mockProvider{name: "test-cloud", healthy: true, chatResp: &adapter.ChatResponse{Model: "test-model", Usage: adapter.UsageResponse{CompletionTokens: 37}}}
    s.pool.Register("fusion-mlx", local, config.BackendConfig{Type: "fusion-mlx", Enabled: true})
    s.pool.Register("test-cloud", cloud, config.BackendConfig{Type: "openai-compatible", Enabled: true, BaseURL: "http://localhost:0"})
    recorder := &fairDispatchCompletionRecorder{}
    ctx := context.WithValue(context.Background(), fairDispatchContextKey{}, recorder)
    provider, _ := s.pool.Get("fusion-mlx")
    s.handleNonStreamChat(ctx, httptest.NewRecorder(), provider, &adapter.ChatRequest{Model: "test-model"}, &router.RouteDecision{Backend: router.LocalBackend}, tokenizer.TokenBudget{InputTokens: 10}, time.Now(), "test")
    if recorder.output != 0 {
        t.Fatalf("cloud fallback charged %d output tokens to original local lease", recorder.output)
    }
    if !recorder.complete {
        t.Fatal("cloud fallback left original local fair lease unsettled")
    }
}

func TestFairTenantIdentitySurvivesAPIKeyRotation(t *testing.T) {
    ctx := context.Background()
    first := middleware.ContextWithPrincipal(ctx, &middleware.Principal{KeyConfig: &config.AuthKeyConfig{Name: "old-key", TeamID: "stable-team"}})
    second := middleware.ContextWithPrincipal(ctx, &middleware.Principal{KeyConfig: &config.AuthKeyConfig{Name: "new-key", TeamID: "stable-team"}})
    if fairTenantIdentity(first) != "stable-team" || fairTenantIdentity(second) != "stable-team" {
        t.Fatalf("rotated key identities = %q and %q, want one stable team", fairTenantIdentity(first), fairTenantIdentity(second))
    }
}

type fairDispatchCompletionRecorder struct {
    mu sync.Mutex
    complete bool
    output int
}

func (r *fairDispatchCompletionRecorder) ObserveOutput(tokens int) {
    r.mu.Lock()
    defer r.mu.Unlock()
    if tokens > r.output {
        r.output = tokens
    }
}

func (r *fairDispatchCompletionRecorder) Close(complete bool) {
    r.mu.Lock()
    defer r.mu.Unlock()
    r.complete = complete
}

func TestFairStreamSettlesAfterCleanFinishReason(t *testing.T) {
    recorder := &fairDispatchCompletionRecorder{}
    ctx := context.WithValue(context.Background(), fairDispatchContextKey{}, recorder)
    observeFairOutput(ctx, 12)
    settleFairOutput(ctx, streamUsageComplete(true, "ch_closed_no_done"))
    recorder.mu.Lock()
    defer recorder.mu.Unlock()
    if !recorder.complete {
        t.Fatal("clean finish_reason stream settled as incomplete")
    }
    if recorder.output != 12 {
        t.Fatalf("observed output = %d, want 12", recorder.output)
    }
}
func TestFairDispatchContextObservesCumulativeUsageOnce(t *testing.T) {
    ctx := context.Background()
    if fairTenantIdentity(ctx) != "anonymous" {
        t.Fatal("unexpected default tenant identity")
    }
    ctx, lease := withFairDispatchForTest(ctx, "team-a", 3)
    observeFairOutput(ctx, 8)
    observeFairOutput(ctx, 8)
    observeFairOutput(ctx, 3)
    if got := lease.testTokens(); got != 8 {
        t.Fatalf("observed cumulative output = %d, want 8", got)
    }
}

func TestFairQueueIsTheOnlyLocalWaitLayerWhenEnabled(t *testing.T) {
    server := miniredis.RunT(t)
    cfg := &config.ConfigSnapshot{Config: config.DefaultConfig()}
    cfg.Config.Routing.Mode = "local"
    cfg.Config.Routing.TierQueue.Enabled = true
    cfg.Config.Routing.TierQueue.MaxConcurrent = 1
    cfg.Config.Routing.FairQueue.Enabled = true
    cfg.Config.Routing.FairQueue.Mode = "enforced"
    cfg.Config.Routing.FairQueue.Redis.Addr = server.Addr()
    cfg.Config.Routing.FairQueue.KeyPrefix = "test:847:single-wait"
    cfg.Config.Routing.FairQueue.MaxConcurrent = 1
    engine := router.NewEngine(cfg, hardware.NewCollector(&cfg.Config.Hardware))
    defer engine.Shutdown()
    s := newTestServer()
    s.router = engine
    s.router.SetLocalReady(true)
    s.pool.Register("fusion-mlx", &mockProvider{name: "fusion-mlx", healthy: true, chatResp: &adapter.ChatResponse{Model: "test-model"}}, config.BackendConfig{Type: "fusion-mlx", Enabled: true})
    fair := engine.LocalFairQueue()
    if fair == nil {
        t.Fatal("fair queue not built with fair_queue enabled")
    }
    seat, err := fair.Acquire(context.Background(), "occupier", 1, 0)
    if err != nil {
        t.Fatal(err)
    }
    tierSeat, err := engine.LocalTierQueue().Acquire(context.Background(), router.TierGeneral)
    if err != nil {
        t.Fatal(err)
    }
    defer tierSeat()
    req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"test-model","messages":[{"role":"user","content":"hi"}]}`))
    rec := httptest.NewRecorder()
    done := make(chan struct{})
    go func() {
        defer close(done)
        s.handleChatCompletions(rec, req)
    }()
    deadline := time.Now().Add(2 * time.Second)
    for time.Now().Before(deadline) && fair.WaiterCount() == 0 {
        time.Sleep(2 * time.Millisecond)
    }
    tierWaiters := 0
    if tq := engine.LocalTierQueue(); tq != nil {
        for _, count := range tq.Waiters() {
            tierWaiters += count
        }
    }
    if fair.WaiterCount() != 1 {
        t.Fatalf("fair waiters = %d, want 1: request must wait at the fair-dispatch point, not hold a second local-slot lease", fair.WaiterCount())
    }
    if tierWaiters != 0 {
        t.Fatalf("tier slot waiters = %d while fair dispatch owns local waiting, want 0", tierWaiters)
    }
    seat.Release()
    <-done
    if rec.Code != http.StatusOK {
        t.Fatalf("dispatched request status = %d body=%s, want 200", rec.Code, rec.Body.String())
    }
}

func TestAnthropicFairAccountingUnavailableRejectsBeforeTierWait(t *testing.T) {
    cfg := &config.ConfigSnapshot{Config: config.DefaultConfig()}
    cfg.Config.Routing.Mode = "local"
    cfg.Config.Routing.TierQueue.Enabled = true
    cfg.Config.Routing.TierQueue.MaxConcurrent = 1
    cfg.Config.Routing.TierQueue.QueueTimeout = 5 * time.Second
    cfg.Config.Routing.FairQueue.Enabled = true
    cfg.Config.Routing.FairQueue.Mode = "enforced"
    cfg.Config.Routing.FairQueue.Redis.Addr = "127.0.0.1:1"
    cfg.Config.Routing.FairQueue.KeyPrefix = "test:871:anthropic-unavailable"
    cfg.Config.Routing.FairQueue.MaxConcurrent = 1
    cfg.Config.Routing.FairQueue.QueueTimeout = 5 * time.Second
    engine := router.NewEngine(cfg, hardware.NewCollector(&cfg.Config.Hardware))
    defer engine.Shutdown()
    provider := &h2MockMessagesProvider{h2MockProvider: h2MockProvider{name: "fusion-mlx"}}
    s := newTestServer()
    s.router = engine
    s.router.SetLocalReady(true)
    s.pool.Register("fusion-mlx", provider, config.BackendConfig{Type: "fusion-mlx", Enabled: true})
    tierSeat, err := engine.LocalTierQueue().Acquire(context.Background(), router.TierGeneral)
    if err != nil {
        t.Fatal(err)
    }
    defer tierSeat()
    req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"test-model","messages":[{"role":"user","content":"hi"}],"max_tokens":16}`))
    rec := httptest.NewRecorder()
    s.handleAnthropicMessages(rec, req)
    if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), router.ErrFairAccountingUnavailable.Error()) {
        t.Fatalf("unavailable fair accounting response = %d body=%s, want 429", rec.Code, rec.Body.String())
    }
    tierWaiters := 0
    for _, count := range engine.LocalTierQueue().Waiters() {
        tierWaiters += count
    }
    if tierWaiters != 0 {
        t.Fatalf("tier waiters = %d after fair accounting rejection, want 0", tierWaiters)
    }
    if provider.streamCalled {
        t.Fatal("fair accounting rejection reached native messages provider")
    }
}

type fairDispatchTestLease struct {
    mu sync.Mutex
    output int
}

func (l *fairDispatchTestLease) ObserveOutput(tokens int) {
    l.mu.Lock()
    defer l.mu.Unlock()
    if tokens > l.output {
        l.output = tokens
    }
}

func (l *fairDispatchTestLease) Close(bool) {}

func (l *fairDispatchTestLease) testTokens() int {
    l.mu.Lock()
    defer l.mu.Unlock()
    return l.output
}

func withFairDispatchForTest(ctx context.Context, tenant string, weight float64) (context.Context, *fairDispatchTestLease) {
    lease := &fairDispatchTestLease{}
    return context.WithValue(ctx, fairDispatchContextKey{}, lease), lease
}

// TestFairResumableStreamSettlesCompleteAfterFinishReason: resumable path
// must use the same streamUsageComplete predicate as the plain stream path —
// finish_reason observed but channel closed before [DONE] (ch_closed_no_done)
// is a complete generation, matching #844 semantics.
func TestFairResumableStreamSettlesCompleteAfterFinishReason(t *testing.T) {
    s := newResumableTestServer(t)
    chunks := append(chunksFor(2), adapter.StreamChunk{
        ID:      "chatcmpl-test",
        Object:  "chat.completion.chunk",
        Created: 1700000000,
        Model:   "qwen-7b",
        Choices: []adapter.ChoiceDelta{{Index: 0, Delta: map[string]string{}, FinishReason: strPtr("stop")}},
    })
    provider := &ctxAwareStreamProvider{name: "fusion-mlx", chunks: chunks}
    s.pool.Register("fusion-mlx", provider, config.BackendConfig{Type: "fusion-mlx", Enabled: true})
    recorder := &fairDispatchCompletionRecorder{}
    ctx := context.WithValue(middleware.InjectRequestID(context.Background(), "req-fair-resume"), fairDispatchContextKey{}, recorder)
    decision := &router.RouteDecision{Backend: router.LocalBackend, Reason: "test"}
    budget := tokenizer.TokenBudget{InputTokens: 5, TotalBudget: 20}
    req := &adapter.ChatRequest{Model: "qwen-7b", Messages: []adapter.ChatMessage{{Role: "user", Content: "hi"}}, Stream: true}
    rec := httptest.NewRecorder()
    s.handleStreamChat(ctx, rec, provider, req, decision, budget, time.Now())
    recorder.mu.Lock()
    defer recorder.mu.Unlock()
    if !recorder.complete {
        t.Fatal("resumable stream with finish_reason but no [DONE] settled incomplete")
    }
}
