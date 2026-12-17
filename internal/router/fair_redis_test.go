package router

import (
    "context"
    "sync"
    "testing"

    "github.com/alicebob/miniredis/v2"
    "github.com/redis/go-redis/v9"
)

func newTestFairRedisClient(t *testing.T, server *miniredis.Miniredis) redis.UniversalClient {
    t.Helper()
    client := redis.NewClient(&redis.Options{Addr: server.Addr()})
    t.Cleanup(func() { _ = client.Close() })
    return client
}

func TestFairRedisLedgersShareWeightNormalizedDebt(t *testing.T) {
    server := miniredis.RunT(t)
    newLedger := func() *fairRedisLedger {
        return newFairRedisLedger(redis.NewClient(&redis.Options{Addr: server.Addr()}), "test:fair", 4096)
    }
    first, second := newLedger(), newLedger()
    candidates := []fairTenant{{ID: "gold", Weight: 3}, {ID: "standard", Weight: 1}}
    for i := 0; i < 40; i++ {
        ledger := first
        if i%2 == 1 {
            ledger = second
        }
        tenant, err := ledger.selectFairTenant(context.Background(), candidates)
        if err != nil {
            t.Fatal(err)
        }
        weight := 1.0
        if tenant == "tenant:gold" {
            weight = 3
        }
        if err := ledger.chargeFairTokens(context.Background(), tenant, 10, weight); err != nil {
            t.Fatal(err)
        }
    }
    if got := first.tokens("gold"); got != 300 {
        t.Fatalf("shared gold tokens = %d, want 300", got)
    }
    if got := first.tokens("standard"); got != 100 {
        t.Fatalf("shared standard tokens = %d, want 100", got)
    }
}

func TestFairRedisDispatchBindsPromptToExactSelectedWaiter(t *testing.T) {
    server := miniredis.RunT(t)
    ledger := newFairRedisLedger(redis.NewClient(&redis.Options{Addr: server.Addr()}), "test:exact-waiter", 16)
    candidates := []fairDispatchCandidate{{Arrival: 1, Tenant: "a", Weight: 1, PromptTokens: 7}, {Arrival: 2, Tenant: "b", Weight: 1, PromptTokens: 1000}}
    if err := ledger.chargeFairTokens(context.Background(), "a", 1000, 1); err != nil {
        t.Fatal(err)
    }
    selected, err := ledger.dispatchFairTenant(context.Background(), candidates)
    if err != nil {
        t.Fatal(err)
    }
    if selected.Tenant != "tenant:b" || selected.Arrival != 2 {
        t.Fatalf("selected waiter = %+v, want tenant:b arrival 2", selected)
    }
    if got := ledger.tokens("a"); got != 1000 {
        t.Fatalf("unselected tenant charged: %d", got)
    }
    if got := ledger.tokens("b"); got != 1000 {
        t.Fatalf("selected waiter prompt tokens = %d, want 1000", got)
    }
}

func TestFairRedisRejectedDispatchLeavesNoWeightOrDebt(t *testing.T) {
    server := miniredis.RunT(t)
    ledger := newFairRedisLedger(redis.NewClient(&redis.Options{Addr: server.Addr()}), "test:dispatch-capacity", 1)
    if err := ledger.chargeFairTokens(context.Background(), "a", 100, 1); err != nil {
        t.Fatal(err)
    }
    if _, err := ledger.dispatchFairTenant(context.Background(), []fairDispatchCandidate{{Arrival: 1, Tenant: "new", Weight: 3, PromptTokens: 7}}); err == nil {
        t.Fatal("capacity rejection unexpectedly dispatched")
    }
    weight, err := ledger.client.HGet(context.Background(), "test:dispatch-capacity:tokens:weights", "tenant:new").Result()
    if err == nil || weight != "" {
        t.Fatalf("capacity rejection left orphan weight %q", weight)
    }
    if got := ledger.tokens("a"); got != 100 {
        t.Fatalf("capacity rejection changed existing debt: %d", got)
    }
}

func TestFairRedisIdleReturnLiftsExistingTenantDebt(t *testing.T) {
    server := miniredis.RunT(t)
    ledger := newFairRedisLedger(redis.NewClient(&redis.Options{Addr: server.Addr()}), "test:atomic-lift", 16)
    if err := ledger.chargeFairTokens(context.Background(), "old", 1000, 1); err != nil {
        t.Fatal(err)
    }
    if err := ledger.chargeFairTokens(context.Background(), "new", 20, 1); err != nil {
        t.Fatal(err)
    }
    selected, err := ledger.dispatchFairTenant(context.Background(), []fairDispatchCandidate{{Arrival: 1, Tenant: "new", Weight: 1, PromptTokens: 10}})
    if err != nil {
        t.Fatal(err)
    }
    if selected.Arrival != 1 || selected.Tenant != "tenant:new" || selected.PromptTokens != 10 {
        t.Fatalf("dispatch result = %+v", selected)
    }
    if got := ledger.tokens("old"); got != 1000 {
        t.Fatalf("dispatch unexpectedly lifted idle debt = %d, want 1000", got)
    }
    if got := ledger.tokens("new"); got != 30 {
        t.Fatalf("dispatch selected debt = %d, want existing 20 plus prompt 10", got)
    }
    if err := ledger.liftFairIdle(context.Background(), []fairTenant{{ID: "new", Weight: 1}}); err != nil {
        t.Fatal(err)
    }
    if got := ledger.tokens("old"); got != 970 {
        t.Fatalf("idle old debt = %d, want 970", got)
    }
    if got := ledger.tokens("new"); got != 0 {
        t.Fatalf("idle selected debt = %d, want 0", got)
    }
}

func TestFairRedisDispatchConcurrentReplicasPreserveWeightedRatio(t *testing.T) {
    server := miniredis.RunT(t)
    first := newFairRedisLedger(redis.NewClient(&redis.Options{Addr: server.Addr()}), "test:replicas", 16)
    second := newFairRedisLedger(redis.NewClient(&redis.Options{Addr: server.Addr()}), "test:replicas", 16)
    var wg sync.WaitGroup
    for i := 0; i < 40; i++ {
        candidates := []fairDispatchCandidate{
            {Arrival: uint64(i*2 + 1), Tenant: "gold", Weight: 3, PromptTokens: 10},
            {Arrival: uint64(i*2 + 2), Tenant: "standard", Weight: 1, PromptTokens: 10},
        }
        for _, ledger := range []*fairRedisLedger{first, second} {
            wg.Add(1)
            go func(ledger *fairRedisLedger) {
                defer wg.Done()
                result, err := ledger.dispatchFairTenant(context.Background(), candidates)
                if err != nil {
                    t.Errorf("dispatch: %v", err)
                    return
                }
                if result.PromptTokens != 10 {
                    t.Errorf("dispatch arrival %d prompt = %d", result.Arrival, result.PromptTokens)
                }
            }(ledger)
        }
        wg.Wait()
    }
    wg.Wait()
    if got := first.tokens("gold"); got != 600 {
        t.Fatalf("gold service = %d, want 600", got)
    }
    if got := first.tokens("standard"); got != 200 {
        t.Fatalf("standard service = %d, want 200", got)
    }
}

func TestFairRedisRejectedTenantDoesNotLeaveWeightOrDebt(t *testing.T) {
    server := miniredis.RunT(t)
    ledger := newFairRedisLedger(redis.NewClient(&redis.Options{Addr: server.Addr()}), "test:capacity", 1)
    if err := ledger.chargeFairTokens(context.Background(), "one", 10, 1); err != nil {
        t.Fatal(err)
    }
    err := ledger.chargeFairTokens(context.Background(), "new", 7, 3)
    if err == nil {
        t.Fatal("new tenant over capacity unexpectedly charged")
    }
    if weight, _ := ledger.client.HGet(context.Background(), "test:capacity:tokens:weights", "tenant:new").Result(); weight != "" {
        t.Fatal("rejected tenant left orphan weight")
    }
    if err := ledger.liftFairIdle(context.Background(), []fairTenant{{ID: "one", Weight: 1}}); err != nil {
        t.Fatal(err)
    }
    if got := ledger.tokens("one"); got != 0 {
        t.Fatalf("existing tenant tokens = %d after lift, want 0", got)
    }
}

func TestFairRedisIdleReturnClampsWeightedDebtAtZero(t *testing.T) {
    server := miniredis.RunT(t)
    ledger := newFairRedisLedger(redis.NewClient(&redis.Options{Addr: server.Addr()}), "test:weighted-idle", 16)
    if err := ledger.chargeFairTokens(context.Background(), "old", 10, 1); err != nil {
        t.Fatal(err)
    }
    if err := ledger.chargeFairTokens(context.Background(), "new", 10, 1); err != nil {
        t.Fatal(err)
    }
    if err := ledger.liftFairIdle(context.Background(), []fairTenant{{ID: "new", Weight: 4}}); err != nil {
        t.Fatalf("weighted idle lift failed: %v", err)
    }
    if got := ledger.tokens("old"); got != 8 {
        t.Fatalf("idle tenant tokens = %d, want 8 after weighted service", got)
    }
    if got := ledger.tokens("new"); got != 0 {
        t.Fatalf("active tenant tokens = %d, want zero", got)
    }
}


func TestFairRedisIdleReturnLiftsDebtWithoutErasingActiveService(t *testing.T) {
    server := miniredis.RunT(t)
    ledger := newFairRedisLedger(redis.NewClient(&redis.Options{Addr: server.Addr()}), "test:idle", 16)
    if err := ledger.chargeFairTokens(context.Background(), "old", 1000, 1); err != nil {
        t.Fatal(err)
    }
    if err := ledger.chargeFairTokens(context.Background(), "new", 10, 1); err != nil {
        t.Fatal(err)
    }
    if err := ledger.liftFairIdle(context.Background(), []fairTenant{{ID: "new", Weight: 1}}); err != nil {
        t.Fatal(err)
    }
    if got := ledger.tokens("old"); got != 990 {
        t.Fatalf("idle old debt = %d, want 990", got)
    }
    if got := ledger.tokens("new"); got != 0 {
        t.Fatalf("active new debt = %d, want 0", got)
    }
}
