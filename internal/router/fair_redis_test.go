package router

import (
    "context"
    "sync"
    "testing"
    "time"

    "github.com/alicebob/miniredis/v2"
    "github.com/redis/go-redis/v9"
)

func newTestFairRedisClient(t *testing.T, server *miniredis.Miniredis) redis.UniversalClient {
    t.Helper()
    client := redis.NewClient(&redis.Options{Addr: server.Addr()})
    t.Cleanup(func() { _ = client.Close() })
    return client
}

func mustW(t *testing.T, l *fairRedisLedger) int {
    n, err := l.waiters(context.Background())
    if err != nil {
        t.Fatal(err)
    }
    return n
}

func TestFairRedisEnforcedBacklogDoesNotStarveLowWeightTenant(t *testing.T) {
    server := miniredis.RunT(t)
    ledger := newFairRedisLedger(redis.NewClient(&redis.Options{Addr: server.Addr()}), "test:864:backlog", 64)
    ctx := context.Background()
    const (
        backlogPerTenant = 24
        promptTokens     = 200
        outputTokens     = 400
        serveTicks       = 10
        maxConcurrent    = 2
    )
    options := fairQueueOptions{QueueTimeout: time.Minute, MaxQueue: 256, MaxPerTenant: 64, MaxConcurrent: maxConcurrent}
    type flight struct {
        tenant    string
        weight    float64
        remaining int
    }
    inFlight := make(map[string]*flight)
    dispatchCount := map[string]int{"tenant:gold": 0, "tenant:standard": 0}
    firstDispatchTick := map[string]int{}
    tick := 0
    markDispatch := func(tenant, id string, weight float64) {
        dispatchCount[tenant]++
        if firstDispatchTick[tenant] == 0 {
            firstDispatchTick[tenant] = tick
        }
        inFlight[id] = &flight{tenant: tenant, weight: weight, remaining: serveTicks}
    }
    // Burst arrivals per tenant like the measured #847 replay (gold first);
    // the first two acquisitions come back active (immediate slot).
    goldQueue := make([]fairRedisWaiter, 0, backlogPerTenant)
    stdQueue := make([]fairRedisWaiter, 0, backlogPerTenant)
    for _, spec := range []struct {
        name   string
        weight float64
        queue  *[]fairRedisWaiter
    }{{"gold", 3, &goldQueue}, {"standard", 1, &stdQueue}} {
        for i := 0; i < backlogPerTenant; i++ {
            waiter, active, err := ledger.acquire(ctx, "tenant:"+spec.name, spec.weight, promptTokens, options)
            if err != nil {
                t.Fatalf("acquire %s: %v", spec.name, err)
            }
            if active {
                markDispatch("tenant:"+spec.name, waiter.ID, spec.weight)
                continue
            }
            *spec.queue = append(*spec.queue, waiter)
        }
    }
    absorb := func(dispatched []fairRedisWaiter) {
        for _, waiter := range dispatched {
            weight := 1.0
            if waiter.Tenant == "tenant:gold" {
                weight = 3
            }
            markDispatch(waiter.Tenant, waiter.ID, weight)
        }
    }
    pump := func() {
        dispatched, err := ledger.release(ctx, "", maxConcurrent)
        if err != nil {
            t.Fatalf("promotion pump: %v", err)
        }
        absorb(dispatched)
    }
    pump()
    for tick = 1; tick <= 600; tick++ {
        server.FastForward(time.Second)
        if err := ledger.expire(ctx, time.Hour); err != nil {
            t.Fatalf("expire: %v", err)
        }
        for id, f := range inFlight {
            f.remaining--
            if f.remaining > 0 {
                // Output tokens charge incrementally while streaming, before release.
                if err := ledger.chargeFairTokens(ctx, f.tenant, outputTokens/serveTicks, f.weight); err != nil {
                    t.Fatalf("output charge: %v", err)
                }
                continue
            }
            if err := ledger.chargeFairTokens(ctx, f.tenant, outputTokens/serveTicks, f.weight); err != nil {
                t.Fatalf("final output charge: %v", err)
            }
            out, err := ledger.release(ctx, id, maxConcurrent)
            if err != nil {
                t.Fatalf("release: %v", err)
            }
            absorb(out)
            delete(inFlight, id)
        }
        pump()
        if tick%50 == 0 {
            t.Logf("tick %d counts=%v debts gold=%d std=%d waiters=%d", tick, dispatchCount, ledger.tokens("gold"), ledger.tokens("standard"), mustW(t, ledger))
        }
        if len(goldQueue) == 0 && len(stdQueue) == 0 && len(inFlight) == 0 {
            break
        }
    }
    if firstDispatchTick["tenant:standard"] == 0 {
        t.Fatalf("standard tenant never dispatched; counts=%v firstTick=%v", dispatchCount, firstDispatchTick)
    }
    if firstDispatchTick["tenant:standard"] > 30 {
        t.Fatalf("standard tenant first dispatch at tick %d, want <= 30; counts=%v", firstDispatchTick["tenant:standard"], dispatchCount)
    }
    goldTotal := dispatchCount["tenant:gold"]
    stdTotal := dispatchCount["tenant:standard"]
    if stdTotal*6 < goldTotal {
        t.Fatalf("starvation: gold dispatched %d vs standard %d, ratio beyond 6:1", goldTotal, stdTotal)
    }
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

func TestFairRedisExpirePreservesCompetingTenantDebt(t *testing.T) {
    server := miniredis.RunT(t)
    ledger := newFairRedisLedger(redis.NewClient(&redis.Options{Addr: server.Addr()}), "test:864:competing", 16)
    ctx := context.Background()
    options := fairQueueOptions{QueueTimeout: time.Hour, MaxQueue: 16, MaxPerTenant: 8, MaxConcurrent: 1}
    if _, active, err := ledger.acquire(ctx, "tenant:gold", 3, 0, options); err != nil || !active {
        t.Fatalf("gold acquire active=%v err=%v", active, err)
    }
    if _, active, err := ledger.acquire(ctx, "tenant:standard", 1, 0, options); err != nil || active {
        t.Fatalf("standard acquire queued expected, active=%v err=%v", active, err)
    }
    if err := ledger.chargeFairTokens(ctx, "gold", 300, 3); err != nil {
        t.Fatal(err)
    }
    if err := ledger.chargeFairTokens(ctx, "standard", 50, 1); err != nil {
        t.Fatal(err)
    }
    if err := ledger.expire(ctx, time.Hour); err != nil {
        t.Fatal(err)
    }
    if got := ledger.tokens("gold"); got != 300 {
        t.Fatalf("expire redistributed competing gold debt: %d, want 300 (deficit signal must survive maintenance ticks)", got)
    }
    if got := ledger.tokens("standard"); got != 50 {
        t.Fatalf("expire redistributed competing standard debt: %d, want 50", got)
    }
}
