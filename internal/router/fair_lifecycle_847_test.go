package router

import (
    "strings"
    "testing"
    "time"

    "github.com/alicebob/miniredis/v2"
    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/hardware"
    "github.com/redis/go-redis/v9"
)

func TestEngineDrainAndApplyClosesReplacedFairQueue(t *testing.T) {
    server := miniredis.RunT(t)
    cfg := &config.ConfigSnapshot{}
    cfg.Config.Routing.Mode = "local"
    cfg.Config.Routing.FairQueue.Enabled = true
    cfg.Config.Routing.FairQueue.Mode = "enforced"
    cfg.Config.Routing.FairQueue.Redis.Addr = server.Addr()
    cfg.Config.Routing.FairQueue.KeyPrefix = "test:847:reload-close"
    engine := NewEngine(cfg, hardware.NewCollector(&cfg.Config.Hardware))
    oldQueue := engine.LocalFairQueue()
    engine.DrainAndApply(cfg)
    if _, err := oldQueue.ledger.(*fairRedisLedger).client.Ping(t.Context()).Result(); err == nil || !strings.Contains(err.Error(), "redis: client is closed") {
        t.Fatalf("replaced Redis queue ping error = %v, want redis: client is closed", err)
    }
    if err := engine.LocalFairQueue().ledger.(*fairRedisLedger).client.Ping(t.Context()).Err(); err != nil {
        t.Fatalf("replacement Redis queue is not healthy: %v", err)
    }
    engine.Shutdown()
}

func TestEngineShutdownClosesFairQueue(t *testing.T) {
    server := miniredis.RunT(t)
    cfg := &config.ConfigSnapshot{}
    cfg.Config.Routing.Mode = "local"
    cfg.Config.Routing.FairQueue.Enabled = true
    cfg.Config.Routing.FairQueue.Mode = "enforced"
    cfg.Config.Routing.FairQueue.Redis.Addr = server.Addr()
    cfg.Config.Routing.FairQueue.KeyPrefix = "test:847:shutdown-close"
    engine := NewEngine(cfg, hardware.NewCollector(&cfg.Config.Hardware))
    queue := engine.LocalFairQueue()
    engine.Shutdown()
    if _, err := queue.ledger.(*fairRedisLedger).client.Ping(t.Context()).Result(); err == nil || !strings.Contains(err.Error(), "redis: client is closed") {
        t.Fatalf("shutdown Redis queue ping error = %v, want redis: client is closed", err)
    }
}

func TestFairQueueProductionIdleWorkerLiftsAndExpiresZeroDebt(t *testing.T) {
    server := miniredis.RunT(t)
    cfg := &config.ConfigSnapshot{}
    cfg.Config.Routing.Mode = "local"
    cfg.Config.Routing.FairQueue.Enabled = true
    cfg.Config.Routing.FairQueue.Mode = "enforced"
    cfg.Config.Routing.FairQueue.Redis.Addr = server.Addr()
    cfg.Config.Routing.FairQueue.KeyPrefix = "test:847:worker"
    cfg.Config.Routing.FairQueue.IdentityTTL = 10 * time.Millisecond
    engine := NewEngine(cfg, hardware.NewCollector(&cfg.Config.Hardware))
    queue := engine.LocalFairQueue()
    ledger := queue.ledger.(*fairRedisLedger)
    if err := ledger.chargeFairTokens(t.Context(), "old", 10, 1); err != nil {
        t.Fatal(err)
    }
    active, err := queue.Acquire(t.Context(), "active", 1, 10)
    if err != nil {
        t.Fatal(err)
    }
    defer engine.Shutdown()
    deadline := time.Now().Add(2 * time.Second)
    for time.Now().Before(deadline) && ledger.tokens("old") != 0 {
        time.Sleep(5 * time.Millisecond)
    }
    if got := ledger.tokens("old"); got != 0 {
        t.Fatalf("production idle worker left dormant debt = %d, want 0", got)
    }
    active.Release()
    // #864: the released tenant keeps its positive debt (fairness state is
    // preserved per the identity-expiry contract); only the zero-debt dormant
    // tenant rows are cleaned up by the TTL worker.
    oldWeightGone := func() bool {
        _, err := ledger.client.HGet(t.Context(), ledger.key+":weights", "tenant:old").Result()
        return err != nil
    }
    deadline = time.Now().Add(2 * time.Second)
    for time.Now().Before(deadline) && !oldWeightGone() {
        time.Sleep(5 * time.Millisecond)
    }
    server.FastForward(time.Second)
    if !oldWeightGone() {
        t.Fatal("production TTL worker left zero-debt dormant identity state")
    }
    if got := ledger.tokens("active"); got != 10 {
        t.Fatalf("production TTL worker erased released tenant debt = %d, want 10", got)
    }
    engine.Shutdown()
}

func TestFairQueueProductionIdleWorkerStopsBeforeRedisClose(t *testing.T) {
    server := miniredis.RunT(t)
    cfg := &config.ConfigSnapshot{}
    cfg.Config.Routing.Mode = "local"
    cfg.Config.Routing.FairQueue.Enabled = true
    cfg.Config.Routing.FairQueue.Mode = "enforced"
    cfg.Config.Routing.FairQueue.Redis.Addr = server.Addr()
    cfg.Config.Routing.FairQueue.KeyPrefix = "test:847:worker-stop"
    engine := NewEngine(cfg, hardware.NewCollector(&cfg.Config.Hardware))
    queue := engine.LocalFairQueue()
    if queue.fairWorker == nil {
        t.Fatal("production fair queue has no lifecycle worker")
    }
    stopped := make(chan struct{})
    go func() {
        engine.Shutdown()
        close(stopped)
    }()
    select {
    case <-stopped:
    case <-time.After(2 * time.Second):
        t.Fatal("fair queue worker did not stop during engine shutdown")
    }
}

func TestFairIdentityExpiryPreservesPositiveDebt(t *testing.T) {
    server := miniredis.RunT(t)
    ledger := newFairRedisLedger(redis.NewClient(&redis.Options{Addr: server.Addr()}), "test:847:identity-expiry", 16)
    if err := ledger.chargeFairTokens(t.Context(), "team", 100, 3); err != nil {
        t.Fatal(err)
    }
    if err := ledger.expireIdle(t.Context(), time.Second); err != nil {
        t.Fatal(err)
    }
    server.FastForward(2 * time.Second)
    if got := ledger.tokens("team"); got != 100 {
        t.Fatalf("identity TTL erased positive debt = %d, want 100", got)
    }
}

func TestFairRedisIdleExpiryCoversTokenAndWeightState(t *testing.T) {
    server := miniredis.RunT(t)
    ledger := newFairRedisLedger(redis.NewClient(&redis.Options{Addr: server.Addr()}), "test:847:expiry", 16)
    if err := ledger.chargeFairTokens(t.Context(), "team", 0, 3); err != nil {
        t.Fatal(err)
    }
    if err := ledger.expireIdle(t.Context(), time.Minute); err != nil {
        t.Fatal(err)
    }
    if server.Exists(ledger.key) || server.Exists(ledger.key+":weights") {
        t.Fatal("idle expiry left zero-debt token/weight identity state")
    }
}

func TestFairRedisSelectAndChargeIsAtomicAcrossReplicas(t *testing.T) {
    server := miniredis.RunT(t)
    ledger := newFairRedisLedger(redis.NewClient(&redis.Options{Addr: server.Addr()}), "test:847:atomic", 16)
    selected, err := ledger.dispatchFairTenant(t.Context(), []fairDispatchCandidate{{Arrival: 1, Tenant: "old", Weight: 1, PromptTokens: 100}, {Arrival: 2, Tenant: "new", Weight: 1, PromptTokens: 100}})
    if err != nil {
        t.Fatal(err)
    }
    if selected.Tenant != "tenant:old" || selected.Arrival != 1 {
        t.Fatalf("initial selection = %+v, want tenant:old arrival 1", selected)
    }
    if got := ledger.tokens("old"); got != 100 {
        t.Fatalf("atomic admission charged tokens = %d, want 100", got)
    }
    selected, err = ledger.dispatchFairTenant(t.Context(), []fairDispatchCandidate{{Arrival: 3, Tenant: "old", Weight: 1, PromptTokens: 100}, {Arrival: 2, Tenant: "new", Weight: 1, PromptTokens: 100}})
    if err != nil {
        t.Fatal(err)
    }
    if selected.Tenant != "tenant:new" || selected.Arrival != 2 {
        t.Fatalf("second selection = %+v, want tenant:new arrival 2 after old tenant charge", selected)
    }
}

func TestFairRedisZeroDebtCandidatePreservesExistingDebt(t *testing.T) {
    server := miniredis.RunT(t)
    ledger := newFairRedisLedger(redis.NewClient(&redis.Options{Addr: server.Addr()}), "test:847:zero-debt", 16)
    if err := ledger.chargeFairTokens(t.Context(), "old", 10, 1); err != nil {
        t.Fatal(err)
    }
    if err := ledger.liftFairIdle(t.Context(), []fairTenant{{ID: "new", Weight: 4}}); err != nil {
        t.Fatal(err)
    }
    if got := ledger.tokens("old"); got != 10 {
        t.Fatalf("zero-debt candidate erased old debt: tokens = %d, want 10", got)
    }
}
