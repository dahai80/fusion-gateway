package router

import (
    "context"
    "errors"
    "testing"
    "time"
)

func TestFairQueueShadowRecordsFairChoiceWithoutReordering(t *testing.T) {
    ledger := newFairMemoryLedger()
    ledger.add("old", 1000, 1)
    ledger.add("new", 0, 1)
    queue := newFairQueue(fairQueueOptions{MaxConcurrent: 1, MaxQueue: 8, QueueTimeout: time.Second, Mode: "shadow"}, ledger)
    occupied, err := queue.Acquire(context.Background(), "occupied", 1, 0)
    if err != nil {
        t.Fatal(err)
    }
    results := make(chan string, 2)
    go func() {
        lease, acquireErr := queue.Acquire(context.Background(), "old", 1, 0)
        if acquireErr != nil {
            results <- acquireErr.Error()
            return
        }
        results <- lease.lease.tenant
        lease.Release()
    }()
    waitForFairWaiters(t, queue, 1)
    go func() {
        lease, acquireErr := queue.Acquire(context.Background(), "new", 1, 0)
        if acquireErr != nil {
            results <- acquireErr.Error()
            return
        }
        results <- lease.lease.tenant
        lease.Release()
    }()
    waitForFairWaiters(t, queue, 2)
    occupied.Release()
    if got := <-results; got != "tenant:old" {
        t.Fatalf("shadow first dispatch = %q, want FIFO tenant:old", got)
    }
    if got := <-results; got != "tenant:new" {
        t.Fatalf("shadow second dispatch = %q, want FIFO tenant:new", got)
    }
    if ledger.shadowSelection == nil || *ledger.shadowSelection != "tenant:new" {
        t.Fatalf("shadow fair candidate = %v, want tenant:new", ledger.shadowSelection)
    }
}

func TestFairLedgerChargesActualTokenDeltas(t *testing.T) {
    ledger := newFairMemoryLedger()
    usage := &fairLease{tenant: "team-a", ledger: ledger, weight: 1}
    if err := usage.dispatch(100); err != nil {
        t.Fatal(err)
    }
    usage.observeOutput(7)
    usage.observeOutput(7)
    usage.observeOutput(3)
    usage.observeOutput(12)
    if got := ledger.normalized("team-a"); got != 112 {
        t.Fatalf("normalized service = %v, want 112 actual tokens from cumulative samples", got)
    }
    usage.close(false)
    if got := ledger.normalized("team-a"); got != 112 {
        t.Fatalf("service after close = %v, want 112 actual tokens", got)
    }
}

func TestFairLedgerWeightNormalizedSelection(t *testing.T) {
    ledger := newFairMemoryLedger()
    ledger.add("gold", 0, 3)
    ledger.add("standard", 0, 1)
    for i := 0; i < 40; i++ {
        tenant, err := ledger.selectFairTenant(context.Background(), []fairTenant{{ID: "gold", Weight: 3}, {ID: "standard", Weight: 1}})
        if err != nil {
            t.Fatal(err)
        }
        ledger.add(tenant, 10, map[string]float64{"tenant:gold": 3, "tenant:standard": 1}[tenant])
    }
    gold := ledger.tokens("gold")
    standard := ledger.tokens("standard")
    if gold != 300 || standard != 100 {
        t.Fatalf("service ratio gold:standard = %d:%d, want 300:100 (3:1)", gold, standard)
    }
}

func TestFairLedgerIdleReturnDoesNotEraseDebt(t *testing.T) {
    ledger := newFairMemoryLedger()
    ledger.add("old", 1000, 1)
    ledger.add("new", 10, 1)
    ledger.liftIdle([]string{"new"})
    if got := ledger.tokens("old"); got != 990 {
        t.Fatalf("idle old debt = %d, want 990", got)
    }
    if got := ledger.tokens("new"); got != 0 {
        t.Fatalf("active new debt = %d, want 0", got)
    }
}

func TestFairQueueWorkConservingAndBounded(t *testing.T) {
    queue := newFairQueue(fairQueueOptions{
        MaxConcurrent: 1,
        MaxQueue: 1,
        MaxPerTenant: 1,
        QueueTimeout: time.Second,
        MaxTenants: 8,
        Mode: "enforced",
    }, newFairMemoryLedger())
    release, err := queue.acquire(context.Background(), "a", 1, 10)
    if err != nil {
        t.Fatal(err)
    }
    ctx, cancel := context.WithCancel(context.Background())
    result := make(chan error, 1)
    var waitingLease *fairLease
    go func() {
        var acquireErr error
        waitingLease, acquireErr = queue.acquire(ctx, "b", 1, 20)
        result <- acquireErr
    }()
    waitForFairWaiters(t, queue, 1)
    if _, err := queue.acquire(context.Background(), "c", 1, 30); err != ErrFairQueueFull {
        t.Fatalf("global cap error = %v, want ErrFairQueueFull", err)
    }
    release.release()
    if err := <-result; err != nil {
        t.Fatal(err)
    }
    if queue.Occupied() != 1 {
        t.Fatal("queue idled while an admitted waiter existed")
    }
    waitingLease.release()
    cancel()
    if queue.Occupied() != 0 {
        t.Fatal("released queue still occupied")
    }
}

func TestFairLedgerTenantStateBounded(t *testing.T) {
    ledger := newFairMemoryLedger()
    ledger.maxTenants = 2
    now := time.Now()
    ledger.now = func() time.Time { return now }
    ledger.add("one", 10, 1)
    now = now.Add(2 * time.Hour)
    ledger.add("two", 10, 1)
    ledger.add("one", 10, 1)
    if ledger.tenantCount() != 2 {
        t.Fatalf("tenant state = %d, want bounded size 2", ledger.tenantCount())
    }
}

func TestFairLeaseReleaseIsIdempotentAndChargesZeroPrompt(t *testing.T) {
    ledger := newFairMemoryLedger()
    queue := newFairQueue(fairQueueOptions{MaxConcurrent: 1, Mode: "enforced"}, ledger)
    release, err := queue.acquire(context.Background(), "a", 1, 0)
    if err != nil {
        t.Fatal(err)
    }
    release.release()
    release.release()
    second, err := queue.acquire(context.Background(), "b", 1, 0)
    if err != nil {
        t.Fatal(err)
    }
    if queue.Occupied() != 1 {
        t.Fatalf("double release admitted extra capacity; occupied=%d", queue.Occupied())
    }
    second.release()
}

func TestFairAccountingCapDoesNotFoldNewIdentityIntoAnotherTenant(t *testing.T) {
    ledger := newFairMemoryLedger()
    ledger.maxTenants = 1
    ledger.add("one", 100, 1)
    if err := ledger.chargeFairTokens(context.Background(), "new", 7, 3); !errors.Is(err, ErrFairAccountingUnavailable) {
        t.Fatalf("new identity at cap error = %v, want fail closed", err)
    }
    if ledger.tokens("one") != 100 {
        t.Fatalf("existing tenant service changed to %d by new identity", ledger.tokens("one"))
    }
    if ledger.tenantCount() != 1 {
        t.Fatalf("tenant count = %d, want 1", ledger.tenantCount())
    }
}

type unavailableFairLedger struct {
    *fairMemoryLedger
}

func (l *unavailableFairLedger) fairAccountingHealth(context.Context) error {
    return ErrFairAccountingUnavailable
}

func TestFairQueueEnforcedRejectsUnavailableSharedAccounting(t *testing.T) {
    queue := newFairQueue(fairQueueOptions{MaxConcurrent: 1, Mode: "enforced"}, &unavailableFairLedger{newFairMemoryLedger()})
    if _, err := queue.acquire(context.Background(), "a", 1, 10); !errors.Is(err, ErrFairAccountingUnavailable) {
        t.Fatalf("acquire error = %v, want ErrFairAccountingUnavailable", err)
    }
    if queue.Occupied() != 0 {
        t.Fatalf("failed acquire occupied %d slots", queue.Occupied())
    }
}

func TestFairQueueEnforcedRejectsPromptAccountingFailure(t *testing.T) {
    ledger := &failingChargeFairLedger{fairMemoryLedger: newFairMemoryLedger()}
    queue := newFairQueue(fairQueueOptions{MaxConcurrent: 1, Mode: "enforced"}, ledger)
    if _, err := queue.acquire(context.Background(), "a", 1, 10); !errors.Is(err, ErrFairAccountingUnavailable) {
        t.Fatalf("acquire error = %v, want ErrFairAccountingUnavailable", err)
    }
    if queue.Occupied() != 0 {
        t.Fatalf("failed charge occupied %d slots", queue.Occupied())
    }
}

type failingChargeFairLedger struct {
    *fairMemoryLedger
}

func (l *failingChargeFairLedger) dispatchFairTenant(context.Context, []fairDispatchCandidate) (fairDispatchResult, error) {
    return fairDispatchResult{}, ErrFairAccountingUnavailable
}

func TestFairMemorySelectAndChargeIsAtomic(t *testing.T) {
    ledger := newFairMemoryLedger()
    selected, err := ledger.dispatchFairTenant(t.Context(), []fairDispatchCandidate{{Arrival: 1, Tenant: "old", Weight: 1, PromptTokens: 100}, {Arrival: 2, Tenant: "new", Weight: 1, PromptTokens: 100}})
    if err != nil {
        t.Fatal(err)
    }
    if selected.Tenant != "tenant:old" {
        t.Fatalf("first selection = %+v, want old", selected)
    }
    selected, err = ledger.dispatchFairTenant(t.Context(), []fairDispatchCandidate{{Arrival: 3, Tenant: "old", Weight: 1, PromptTokens: 100}, {Arrival: 4, Tenant: "new", Weight: 1, PromptTokens: 100}})
    if err != nil {
        t.Fatal(err)
    }
    if selected.Tenant != "tenant:new" {
        t.Fatalf("second selection = %+v, want new after old charge", selected)
    }
}

func TestFairMemoryCapacityRejectsSelectionWithoutNilPanic(t *testing.T) {
    ledger := newFairMemoryLedger()
    ledger.maxTenants = 1
    ledger.add("one", 10, 1)
    _, err := ledger.dispatchFairTenant(t.Context(), []fairDispatchCandidate{{Arrival: 1, Tenant: "one", Weight: 1, PromptTokens: 1}, {Arrival: 2, Tenant: "two", Weight: 1, PromptTokens: 1}})
    if !errors.Is(err, ErrFairAccountingUnavailable) {
        t.Fatalf("over-capacity selection error = %v, want fail closed", err)
    }
    if ledger.tenantCount() != 1 || ledger.tokens("one") != 10 {
        t.Fatalf("capacity failure polluted state: tenants=%d tokens=%d", ledger.tenantCount(), ledger.tokens("one"))
    }
}

func TestFairShadowObservationDoesNotChargeEnforcedDebt(t *testing.T) {
    ledger := newFairMemoryLedger()
    queue := newFairQueue(fairQueueOptions{MaxConcurrent: 1, QueueTimeout: time.Second, Mode: "shadow"}, ledger)
    first, err := queue.Acquire(t.Context(), "a", 1, 100)
    if err != nil {
        t.Fatal(err)
    }
    first.ObserveOutput(25)
    first.Close(true)
    first.Release()
    second, err := queue.Acquire(t.Context(), "b", 1, 50)
    if err != nil {
        t.Fatal(err)
    }
    second.Release()
    if got := ledger.tokens("a"); got != 0 {
        t.Fatalf("shadow observation changed enforced tenant debt = %d, want 0", got)
    }
    if got := ledger.tokens("b"); got != 0 {
        t.Fatalf("shadow dispatch changed enforced tenant debt = %d, want 0", got)
    }
}

func waitForFairWaiters(t *testing.T, queue *fairQueue, want int) {
    t.Helper()
    deadline := time.Now().Add(2 * time.Second)
    for time.Now().Before(deadline) {
        if queue.WaiterCount() == want {
            return
        }
        time.Sleep(time.Millisecond)
    }
    t.Fatalf("waiters = %d, want %d", queue.WaiterCount(), want)
}
