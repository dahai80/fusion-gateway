package router

import (
    "context"
    "errors"
    "strings"
    "sync"
    "testing"
    "time"

    "github.com/alicebob/miniredis/v2"
    "github.com/fusion-gateway/fusion-gateway/internal/config"
)

func TestBuildFairQueueLocalOnlyAndHotReloadable(t *testing.T) {
    cfg := &config.ConfigSnapshot{}
    cfg.Config.Routing.Mode = "local"
    cfg.Config.Routing.FairQueue.Enabled = true
    cfg.Config.Routing.FairQueue.Mode = "shadow"
    cfg.Config.Routing.FairQueue.MaxConcurrent = 2
    cfg.Config.Routing.FairQueue.MaxQueue = 16
    queue := buildFairQueue(cfg)
    if queue == nil {
        t.Fatal("fair queue not built for local mode")
    }
    if cap(queue.sem) != 2 {
        t.Fatalf("fair queue capacity = %d, want 2", cap(queue.sem))
    }
    cfg.Config.Routing.Mode = "hybrid"
    if buildFairQueue(cfg) != nil {
        t.Fatal("hybrid mode unexpectedly built fair queue")
    }
}

func TestBuildFairQueueEnforcedUsesSharedRedisAccounting(t *testing.T) {
    server := miniredis.RunT(t)
    cfg := &config.ConfigSnapshot{}
    cfg.Config.Routing.Mode = "local"
    cfg.Config.Routing.FairQueue.Enabled = true
    cfg.Config.Routing.FairQueue.Mode = "enforced"
    cfg.Config.Routing.FairQueue.Redis.Addr = server.Addr()
    cfg.Config.Routing.FairQueue.KeyPrefix = "test:847:shared"
    first := buildFairQueue(cfg)
    second := buildFairQueue(cfg)
    if first == nil || second == nil {
        t.Fatal("shared fair queues not built")
    }
    defer first.Close()
    defer second.Close()
    if _, ok := first.ledger.(*fairRedisLedger); !ok {
        t.Fatalf("enforced configured Redis ledger = %T, want *fairRedisLedger", first.ledger)
    }
    lease, err := first.Acquire(context.Background(), "gold", 3, 0)
    if err != nil {
        t.Fatal(err)
    }
    lease.ObserveOutput(30)
    lease.Close(true)
    lease.Release()
    lease, err = second.Acquire(context.Background(), "standard", 1, 0)
    if err != nil {
        t.Fatal(err)
    }
    lease.ObserveOutput(10)
    lease.Close(true)
    lease.Release()
    if got := first.ledger.(*fairRedisLedger).tokens("gold"); got != 30 {
        t.Fatalf("first replica gold service = %d, want 30", got)
    }
    if got := second.ledger.(*fairRedisLedger).tokens("standard"); got != 10 {
        t.Fatalf("second replica standard service = %d, want 10", got)
    }
}

func TestFairQueueAccountingFailureDoesNotStrandOtherWaiters(t *testing.T) {
    ledger := &failSelectedChargeFairLedger{fairMemoryLedger: newFairMemoryLedger(), failTenant: "tenant:bad"}
    queue := newFairQueue(fairQueueOptions{MaxConcurrent: 1, Mode: "enforced", QueueTimeout: 5 * time.Second}, ledger)
    occupied, err := queue.Acquire(context.Background(), "occupier", 1, 0)
    if err != nil {
        t.Fatal(err)
    }
    results := make(chan error, 2)
    go func() {
        _, acquireErr := queue.Acquire(context.Background(), "bad", 1, 7)
        results <- acquireErr
    }()
    waitForFairWaiters(t, queue, 1)
    go func() {
        lease, acquireErr := queue.Acquire(context.Background(), "good", 1, 5)
        if acquireErr == nil {
            lease.Release()
        }
        results <- acquireErr
    }()
    waitForFairWaiters(t, queue, 2)
    occupied.Release()
    for i := 0; i < 2; i++ {
        select {
        case err := <-results:
            if err != nil && !errors.Is(err, ErrFairAccountingUnavailable) {
                t.Fatalf("unexpected acquire error: %v", err)
            }
        case <-time.After(3 * time.Second):
            t.Fatal("accounting failure stranded another waiter")
        }
    }
    if queue.WaiterCount() != 0 || queue.Occupied() != 0 {
        t.Fatalf("failed commit retained state: waiters=%d occupied=%d", queue.WaiterCount(), queue.Occupied())
    }
}

type failSelectedChargeFairLedger struct {
    *fairMemoryLedger
    failTenant string
}

func (l *failSelectedChargeFairLedger) dispatchFairTenant(ctx context.Context, candidates []fairDispatchCandidate) (fairDispatchResult, error) {
    for _, candidate := range candidates {
        if l.canonicalFairTenant(candidate.Tenant) == l.failTenant {
            return fairDispatchResult{}, ErrFairAccountingUnavailable
        }
    }
    return l.fairMemoryLedger.dispatchFairTenant(ctx, candidates)
}

func TestFairQueueCancelledWaiterCannotConsumeCommittedCapacity(t *testing.T) {
    ledger := &blockingDispatchFairLedger{fairMemoryLedger: newFairMemoryLedger(), blockTenant: "tenant:cancelled", started: make(chan struct{}), unblock: make(chan struct{})}
    queue := newFairQueue(fairQueueOptions{MaxConcurrent: 1, Mode: "enforced", QueueTimeout: 5 * time.Second}, ledger)
    occupied, err := queue.Acquire(context.Background(), "occupier", 1, 0)
    if err != nil {
        t.Fatal(err)
    }
    ctx, cancel := context.WithCancel(context.Background())
    result := make(chan error, 1)
    var committed *FairLease
    go func() {
        var acquireErr error
        committed, acquireErr = queue.Acquire(ctx, "cancelled", 1, 11)
        result <- acquireErr
    }()
    waitForFairWaiters(t, queue, 1)
    go occupied.Release()
    select {
    case <-ledger.started:
    case <-time.After(3 * time.Second):
        t.Fatal("selected waiter never entered accounting")
    }
    cancel()
    close(ledger.unblock)
    select {
    case err := <-result:
        if !errors.Is(err, context.Canceled) {
            t.Fatalf("cancelled waiter acquired capacity: lease=%v err=%v", committed, err)
        }
    case <-time.After(3 * time.Second):
        t.Fatal("cancelled waiter stranded")
    }
    if committed != nil {
        committed.Release()
    }
    if queue.Occupied() != 0 || queue.WaiterCount() != 0 {
        t.Fatalf("cancelled waiter retained queue capacity: occupied=%d waiters=%d", queue.Occupied(), queue.WaiterCount())
    }
    if got := ledger.tokens("cancelled"); got != 11 {
        t.Fatalf("cancelled waiter prompt charges = %d, want exactly one 11-token admission charge", got)
    }
}

type blockingDispatchFairLedger struct {
    *fairMemoryLedger
    blockTenant string
    started chan struct{}
    unblock chan struct{}
    once sync.Once
}

func (l *blockingDispatchFairLedger) dispatchFairTenant(ctx context.Context, candidates []fairDispatchCandidate) (fairDispatchResult, error) {
    for _, candidate := range candidates {
        if l.canonicalFairTenant(candidate.Tenant) == l.blockTenant {
            l.once.Do(func() { close(l.started) })
            <-l.unblock
        }
    }
    return l.fairMemoryLedger.dispatchFairTenant(ctx, candidates)
}

func TestFairReplicasShareRemoteCandidatesAndCapacity(t *testing.T) {
    server := miniredis.RunT(t)
    options := fairQueueOptions{MaxConcurrent: 2, MaxQueue: 8, QueueTimeout: 5 * time.Second, Mode: "enforced"}
    first := newFairQueue(options, newFairRedisLedger(newTestFairRedisClient(t, server), "test:847:remote-candidates", 16))
    second := newFairQueue(options, newFairRedisLedger(newTestFairRedisClient(t, server), "test:847:remote-candidates", 16))
    firstOccupying, err := first.Acquire(t.Context(), "first-occupying", 1, 0)
    if err != nil {
        t.Fatal(err)
    }
    secondOccupying, err := second.Acquire(t.Context(), "second-occupying", 1, 0)
    if err != nil {
        t.Fatal(err)
    }
    defer secondOccupying.Release()
    if err := first.ledger.chargeFairTokens(t.Context(), "a", 100, 1); err != nil {
        t.Fatal(err)
    }
    type acquired struct {
        replica int
        lease *FairLease
        err error
    }
    results := make(chan acquired, 2)
    go func() {
        lease, acquireErr := first.Acquire(t.Context(), "a", 1, 100)
        results <- acquired{replica: 1, lease: lease, err: acquireErr}
    }()
    waitForFairWaiters(t, first, 1)
    go func() {
        lease, acquireErr := second.Acquire(t.Context(), "b", 1, 100)
        results <- acquired{replica: 2, lease: lease, err: acquireErr}
    }()
    waitForFairWaiters(t, second, 2)
    firstOccupying.Release()
    var selected acquired
    select {
    case selected = <-results:
    case <-time.After(3 * time.Second):
        t.Fatal("shared queue did not dispatch a remote waiter")
    }
    if selected.err != nil || selected.replica != 2 || selected.lease == nil || selected.lease.lease.tenant != "tenant:b" {
        t.Fatalf("first shared-capacity dispatch = replica %d lease %+v err %v, want replica 2 tenant:b with lower shared debt", selected.replica, selected.lease, selected.err)
    }
    if selected.lease != nil {
        selected.lease.Release()
    }
}

func TestFairTenantAcrossReplicasReceivesOneConfiguredShare(t *testing.T) {
    server := miniredis.RunT(t)
    options := fairQueueOptions{MaxConcurrent: 1, MaxQueue: 4, QueueTimeout: 5 * time.Second, Mode: "enforced"}
    first := newFairQueue(options, newFairRedisLedger(newTestFairRedisClient(t, server), "test:847:replica-share", 16))
    second := newFairQueue(options, newFairRedisLedger(newTestFairRedisClient(t, server), "test:847:replica-share", 16))
    t.Cleanup(func() { _ = first.Close(); _ = second.Close() })
    occupier, err := first.Acquire(context.Background(), "occupying", 1, 0)
    if err != nil {
        t.Fatal(err)
    }
    result := make(chan error, 1)
    go func() {
        lease, acquireErr := second.Acquire(context.Background(), "occupying", 1, 0)
        if acquireErr == nil {
            lease.Release()
        }
        result <- acquireErr
    }()
    waitForFairWaiters(t, first, 1)
    select {
    case err := <-result:
        t.Fatalf("second replica admitted while shared capacity occupied: %v", err)
    default:
    }
    occupier.Release()
    if err := <-result; err != nil {
        t.Fatalf("queued cross-replica waiter not dispatched on release: %v", err)
    }
}

type recordingDispatchFairLedger struct {
    fairMemoryLedger
    mu sync.Mutex
    selected []string
}

func (l *recordingDispatchFairLedger) dispatchFairTenant(ctx context.Context, candidates []fairDispatchCandidate) (fairDispatchResult, error) {
    selected, err := l.fairMemoryLedger.dispatchFairTenant(ctx, candidates)
    if err == nil {
        l.mu.Lock()
        l.selected = append(l.selected, selected.Tenant)
        l.mu.Unlock()
    }
    return selected, err
}

func TestFairQueueConcurrentWeightedTenantsReceiveConfiguredShare(t *testing.T) {
    ledger := &recordingDispatchFairLedger{fairMemoryLedger: *newFairMemoryLedger()}
    queue := newFairQueue(fairQueueOptions{MaxConcurrent: 1, MaxQueue: 128, MaxPerTenant: 64, QueueTimeout: 5 * time.Second, Mode: "enforced"}, ledger)
    t.Cleanup(func() { _ = queue.Close() })
    occupier, err := queue.Acquire(t.Context(), "occupier", 1, 0)
    if err != nil {
        t.Fatal(err)
    }
    type dispatched struct {
        tenant string
        err error
    }
    results := make(chan dispatched, 120)
    var workers sync.WaitGroup
    workers.Add(120)
    for _, tenant := range []struct {
        name string
        weight float64
    }{{name: "gold", weight: 3}, {name: "standard", weight: 1}} {
        for range 60 {
            go func() {
                defer workers.Done()
                lease, acquireErr := queue.Acquire(t.Context(), tenant.name, tenant.weight, 10)
                if acquireErr == nil {
                    lease.Release()
                }
                results <- dispatched{tenant: tenant.name, err: acquireErr}
            }()
        }
    }
    waitForFairWaiters(t, queue, 120)
    occupier.Release()
    for range 80 {
        result := <-results
        if result.err != nil {
            t.Fatal(result.err)
        }
    }
    ledger.mu.Lock()
    selectedCount := len(ledger.selected)
    if selectedCount < 81 {
        ledger.mu.Unlock()
        t.Fatalf("recorded dispatch selections = %d, want at least 80", selectedCount)
    }
    counts := map[string]int{}
    for _, tenant := range ledger.selected[1:81] {
        counts[strings.TrimPrefix(tenant, "tenant:")]++
    }
    ledger.mu.Unlock()
    if counts["gold"] != 60 || counts["standard"] != 20 {
        t.Fatalf("backlogged weighted service gold:standard = %d:%d, want 60:20", counts["gold"], counts["standard"])
    }
    for range 40 {
        result := <-results
        if result.err != nil {
            t.Fatal(result.err)
        }
    }
    workers.Wait()
    gold := ledger.tokens("gold")
    standard := ledger.tokens("standard")
    if gold+standard != 1200 {
        t.Fatalf("charged work = %d, want 1200 conserved tokens", gold+standard)
    }
    if queue.WaiterCount() != 0 || queue.Occupied() != 0 {
        t.Fatalf("queue retained state after concurrent workers: waiters=%d occupied=%d", queue.WaiterCount(), queue.Occupied())
    }
}

func TestFairQueueCommittedAccountingFailureRejectsAndReleasesSlot(t *testing.T) {
    server := miniredis.RunT(t)
    queue := newFairQueue(fairQueueOptions{MaxConcurrent: 1, Mode: "enforced", QueueTimeout: 5 * time.Second}, newFairRedisLedger(newTestFairRedisClient(t, server), "test:847:failure", 16))
    occupied, err := queue.Acquire(context.Background(), "occupier", 1, 0)
    if err != nil {
        t.Fatal(err)
    }
    result := make(chan error, 1)
    go func() {
        _, acquireErr := queue.Acquire(context.Background(), "waiting", 1, 1)
        result <- acquireErr
    }()
    waitForFairWaiters(t, queue, 1)
    server.Close()
    occupied.Release()
    select {
    case err := <-result:
        if !errors.Is(err, ErrFairAccountingUnavailable) {
            t.Fatalf("committed accounting failure = %v, want ErrFairAccountingUnavailable", err)
        }
    case <-time.After(10 * time.Second):
        t.Fatal("accounting failure left waiter stranded")
    }
    if queue.WaiterCount() != 0 || queue.Occupied() != 0 {
        t.Fatalf("failed commit retained state: waiters=%d occupied=%d", queue.WaiterCount(), queue.Occupied())
    }
}

func TestFairSharedWaiterCancellationCleansSharedState(t *testing.T) {
    server := miniredis.RunT(t)
    queue := newFairQueue(fairQueueOptions{MaxConcurrent: 1, MaxQueue: 8, MaxPerTenant: 8, QueueTimeout: 5 * time.Second, Mode: "enforced"}, newFairRedisLedger(newTestFairRedisClient(t, server), "test:871:cancel-clean", 16))
    t.Cleanup(func() { _ = queue.Close() })
    occupier, err := queue.Acquire(context.Background(), "occupier", 1, 0)
    if err != nil {
        t.Fatal(err)
    }
    defer occupier.Release()
    ctx, cancel := context.WithCancel(context.Background())
    result := make(chan error, 1)
    go func() {
        lease, acquireErr := queue.Acquire(ctx, "waiter", 1, 10)
        if acquireErr == nil {
            lease.Release()
        }
        result <- acquireErr
    }()
    waitForFairWaiters(t, queue, 1)
    cancel()
    select {
    case err := <-result:
        if !errors.Is(err, context.Canceled) {
            t.Fatalf("cancelled waiter error = %v, want context.Canceled", err)
        }
    case <-time.After(2 * time.Second):
        t.Fatal("cancelled shared waiter stranded")
    }
    if queue.WaiterCount() != 0 || queue.Occupied() != 1 {
        t.Fatalf("cancelled waiter left shared queue state: waiters=%d occupied=%d", queue.WaiterCount(), queue.Occupied())
    }
}

func TestFairSharedQueueGlobalCapEnforcedAcrossReplicas(t *testing.T) {
    server := miniredis.RunT(t)
    options := fairQueueOptions{MaxConcurrent: 1, MaxQueue: 1, MaxPerTenant: 8, QueueTimeout: 5 * time.Second, Mode: "enforced"}
    first := newFairQueue(options, newFairRedisLedger(newTestFairRedisClient(t, server), "test:847:shared-cap", 16))
    second := newFairQueue(options, newFairRedisLedger(newTestFairRedisClient(t, server), "test:847:shared-cap", 16))
    t.Cleanup(func() { _ = first.Close(); _ = second.Close() })
    occupier, err := first.Acquire(context.Background(), "occupier", 1, 0)
    if err != nil {
        t.Fatal(err)
    }
    result := make(chan error, 1)
    go func() {
        lease, acquireErr := first.Acquire(context.Background(), "b", 1, 10)
        if acquireErr == nil {
            lease.Release()
        }
        result <- acquireErr
    }()
    waitForFairWaiters(t, second, 1)
    if _, err := second.Acquire(context.Background(), "c", 1, 10); !errors.Is(err, ErrFairQueueFull) {
        t.Fatalf("cross-replica global cap error = %v, want ErrFairQueueFull", err)
    }
    occupier.Release()
    if err := <-result; err != nil {
        t.Fatal(err)
    }
}

func TestFairSharedQueueTenantCapEnforcedAcrossReplicas(t *testing.T) {
    server := miniredis.RunT(t)
    options := fairQueueOptions{MaxConcurrent: 1, MaxQueue: 8, MaxPerTenant: 1, QueueTimeout: 5 * time.Second, Mode: "enforced"}
    first := newFairQueue(options, newFairRedisLedger(newTestFairRedisClient(t, server), "test:847:shared-tenant-cap", 16))
    second := newFairQueue(options, newFairRedisLedger(newTestFairRedisClient(t, server), "test:847:shared-tenant-cap", 16))
    t.Cleanup(func() { _ = first.Close(); _ = second.Close() })
    occupier, err := first.Acquire(context.Background(), "occupier", 1, 0)
    if err != nil {
        t.Fatal(err)
    }
    result := make(chan error, 1)
    go func() {
        lease, acquireErr := first.Acquire(context.Background(), "b", 1, 10)
        if acquireErr == nil {
            lease.Release()
        }
        result <- acquireErr
    }()
    waitForFairWaiters(t, second, 1)
    if _, err := second.Acquire(context.Background(), "b", 1, 10); !errors.Is(err, ErrFairTenantQueueFull) {
        t.Fatalf("cross-replica tenant cap error = %v, want ErrFairTenantQueueFull", err)
    }
    occupier.Release()
    if err := <-result; err != nil {
        t.Fatal(err)
    }
}

func TestFairSharedWaiterTimeoutCleansSharedState(t *testing.T) {
    server := miniredis.RunT(t)
    queue := newFairQueue(fairQueueOptions{MaxConcurrent: 1, MaxQueue: 8, MaxPerTenant: 8, QueueTimeout: 100 * time.Millisecond, Mode: "enforced"}, newFairRedisLedger(newTestFairRedisClient(t, server), "test:847:timeout-clean", 16))
    t.Cleanup(func() { _ = queue.Close() })
    occupier, err := queue.Acquire(context.Background(), "occupier", 1, 0)
    if err != nil {
        t.Fatal(err)
    }
    if _, err := queue.Acquire(context.Background(), "waiter", 1, 10); !errors.Is(err, ErrFairQueueTimeout) {
        t.Fatalf("queued waiter error = %v, want ErrFairQueueTimeout", err)
    }
    if queue.WaiterCount() != 0 {
        t.Fatalf("timed-out waiter left shared queue state: waiters=%d", queue.WaiterCount())
    }
    occupier.Release()
    lease, err := queue.Acquire(context.Background(), "next", 1, 10)
    if err != nil {
        t.Fatalf("post-timeout acquire failed: %v", err)
    }
    lease.Release()
}

// TestFairQueueDefaultConcurrencyMatchesLocalSlotDefault: an enabled fair
// queue with unset max_concurrent must default to 8 — the same default as
// routing.local_priority.max_concurrent — so shadow mode does not silently
// clamp local concurrency to 1 (issue #847 shadow-beside-FCFS semantics).
func TestFairQueueDefaultConcurrencyMatchesLocalSlotDefault(t *testing.T) {
    cfg := &config.ConfigSnapshot{Config: config.DefaultConfig()}
    cfg.Config.Routing.Mode = "local"
    cfg.Config.Routing.FairQueue.Enabled = true
    cfg.Config.Routing.FairQueue.Mode = "shadow"
    queue := buildFairQueue(cfg)
    if queue == nil {
        t.Fatal("buildFairQueue returned nil for enabled shadow mode")
    }
    defer queue.Close()
    if queue.maxConcurrent != 8 {
        t.Fatalf("fair queue default max_concurrent = %d, want 8 (local slot default)", queue.maxConcurrent)
    }
}
