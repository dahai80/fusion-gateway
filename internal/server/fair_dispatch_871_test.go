package server

// Issue #871: /v1/messages must treat fair dispatch as THE single local wait
// layer, matching /v1/chat/completions (#847). While fair dispatch owns local
// waiting, the Anthropic handler must not acquire or wait on ordinary/tier
// local slot capacity — a request holding a tier lease while queued at fair
// dispatch double-counts local concurrency and hides remote candidates.

import (
    "context"
    "net/http"
    "net/http/httptest"
    "strings"
    "testing"
    "time"

    "github.com/alicebob/miniredis/v2"
    "github.com/fusion-gateway/fusion-gateway/internal/adapter"
    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/hardware"
    "github.com/fusion-gateway/fusion-gateway/internal/router"
)

func new871FairTestServer(t *testing.T) (*Server, *router.Engine, *miniredis.Miniredis) {
    t.Helper()
    server := miniredis.RunT(t)
    cfg := &config.ConfigSnapshot{Config: config.DefaultConfig()}
    cfg.Config.Routing.Mode = "local"
    cfg.Config.Routing.TierQueue.Enabled = true
    cfg.Config.Routing.TierQueue.MaxConcurrent = 1
    cfg.Config.Routing.FairQueue.Enabled = true
    cfg.Config.Routing.FairQueue.Mode = "enforced"
    cfg.Config.Routing.FairQueue.Redis.Addr = server.Addr()
    cfg.Config.Routing.FairQueue.KeyPrefix = "test:871:messages"
    cfg.Config.Routing.FairQueue.MaxConcurrent = 1
    engine := router.NewEngine(cfg, hardware.NewCollector(&cfg.Config.Hardware))
    t.Cleanup(engine.Shutdown)
    s := newTestServer()
    s.cfg = cfg
    s.router = engine
    s.router.SetLocalReady(true)
    s.pool.Register("fusion-mlx", &mockProvider{name: "fusion-mlx", healthy: true, chatResp: &adapter.ChatResponse{Model: "test-model"}}, config.BackendConfig{Type: "fusion-mlx", Enabled: true})
    if engine.LocalFairQueue() == nil {
        t.Fatal("fair queue not built with fair_queue enabled")
    }
    return s, engine, server
}

func tierWaiterCount871(engine *router.Engine) int {
    total := 0
    if tq := engine.LocalTierQueue(); tq != nil {
        for _, count := range tq.Waiters() {
            total += count
        }
    }
    return total
}

// Test871_FairQueueIsTheOnlyLocalWaitLayerForMessages: with both the tier
// seat and the fair seat occupied, a /v1/messages request must queue at fair
// dispatch only — zero tier waiters, exactly one fair waiter.
func Test871_FairQueueIsTheOnlyLocalWaitLayerForMessages(t *testing.T) {
    s, engine, _ := new871FairTestServer(t)
    fair := engine.LocalFairQueue()
    seat, err := fair.Acquire(context.Background(), "occupier", 1, 0)
    if err != nil {
        t.Fatal(err)
    }
    tierSeat, err := engine.LocalTierQueue().Acquire(context.Background(), router.TierGeneral)
    if err != nil {
        t.Fatal(err)
    }
    defer tierSeat()
    body := `{"model":"test-model","max_tokens":16,"stream":false,"messages":[{"role":"user","content":"hi"}]}`
    req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
    req = req.WithContext(config.WithSnapshot(req.Context(), s.cfg))
    rec := httptest.NewRecorder()
    done := make(chan struct{})
    go func() {
        defer close(done)
        s.handleAnthropicMessages(rec, req)
    }()
    deadline := time.Now().Add(2 * time.Second)
    for time.Now().Before(deadline) && fair.WaiterCount() == 0 {
        time.Sleep(2 * time.Millisecond)
    }
    if fair.WaiterCount() != 1 {
        t.Fatalf("fair waiters = %d, want 1: /v1/messages must wait at the fair-dispatch point, not hold a tier lease while queued", fair.WaiterCount())
    }
    if waiters := tierWaiterCount871(engine); waiters != 0 {
        t.Fatalf("tier slot waiters = %d while fair dispatch owns local waiting, want 0", waiters)
    }
    seat.Release()
    <-done
    if rec.Code != http.StatusOK {
        t.Fatalf("dispatched /v1/messages request status = %d body=%s, want 200", rec.Code, rec.Body.String())
    }
}

func Test871_ShadowFairDispatchRetainsTierAdmission(t *testing.T) {
    s, engine, _ := new871FairTestServer(t)
    cfg := s.cfg
    cfg.Config.Routing.FairQueue.Mode = "shadow"
    engine = router.NewEngine(cfg, hardware.NewCollector(&cfg.Config.Hardware))
    t.Cleanup(engine.Shutdown)
    s.router = engine
    s.router.SetLocalReady(true)
    fair := engine.LocalFairQueue()
    seat, err := fair.Acquire(context.Background(), "occupier", 1, 0)
    if err != nil {
        t.Fatal(err)
    }
    defer seat.Release()
    tierSeat, err := engine.LocalTierQueue().Acquire(context.Background(), router.TierGeneral)
    if err != nil {
        t.Fatal(err)
    }
    defer tierSeat()
    ctx, cancel := context.WithCancel(context.Background())
    defer cancel()
    body := `{"model":"test-model","max_tokens":16,"stream":false,"messages":[{"role":"user","content":"hi"}]}`
    req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
    req = req.WithContext(config.WithSnapshot(ctx, cfg))
    rec := httptest.NewRecorder()
    done := make(chan struct{})
    go func() {
        defer close(done)
        s.handleAnthropicMessages(rec, req)
    }()
    deadline := time.Now().Add(2 * time.Second)
    for time.Now().Before(deadline) && tierWaiterCount871(engine) == 0 {
        time.Sleep(2 * time.Millisecond)
    }
    if waiters := tierWaiterCount871(engine); waiters != 1 {
        t.Fatalf("shadow fair dispatch tier waiters = %d, want 1", waiters)
    }
    cancel()
    select {
    case <-done:
    case <-time.After(3 * time.Second):
        t.Fatal("shadow fair dispatch request did not cancel tier wait")
    }
}

// Test871_MessagesFairWaitCancelCompletesWithoutSlotLeak: a /v1/messages
// request cancelled while queued at fair dispatch must return promptly with
// no fair or tier waiters left behind.
func Test871_MessagesFairWaitCancelCompletesWithoutSlotLeak(t *testing.T) {
    s, engine, _ := new871FairTestServer(t)
    fair := engine.LocalFairQueue()
    seat, err := fair.Acquire(context.Background(), "occupier", 1, 0)
    if err != nil {
        t.Fatal(err)
    }
    tierSeat, err := engine.LocalTierQueue().Acquire(context.Background(), router.TierGeneral)
    if err != nil {
        t.Fatal(err)
    }
    defer tierSeat()
    ctx, cancel := context.WithCancel(context.Background())
    body := `{"model":"test-model","max_tokens":16,"stream":false,"messages":[{"role":"user","content":"hi"}]}`
    req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
    req = req.WithContext(config.WithSnapshot(ctx, s.cfg))
    rec := httptest.NewRecorder()
    done := make(chan struct{})
    go func() {
        defer close(done)
        s.handleAnthropicMessages(rec, req)
    }()
    deadline := time.Now().Add(2 * time.Second)
    for time.Now().Before(deadline) && fair.WaiterCount() == 0 {
        time.Sleep(2 * time.Millisecond)
    }
    cancel()
    select {
    case <-done:
    case <-time.After(3 * time.Second):
        t.Fatal("cancelled /v1/messages request did not return while queued at fair dispatch")
    }
    if fair.WaiterCount() != 0 {
        t.Fatalf("fair waiters = %d after cancellation, want 0 (lease leak)", fair.WaiterCount())
    }
    if waiters := tierWaiterCount871(engine); waiters != 0 {
        t.Fatalf("tier slot waiters = %d after cancellation, want 0 (slot leak)", waiters)
    }
    seat.Release()
}
