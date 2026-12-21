package router

import (
    "context"
    "crypto/rand"
    "errors"
    "fmt"
    "log/slog"
    "sort"
    "strings"
    "sync"
    "sync/atomic"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/lifecycle"
    "github.com/fusion-gateway/fusion-gateway/internal/observability"
    "github.com/redis/go-redis/v9"
)

var (
    ErrFairQueueFull = errors.New("fair queue global capacity reached")
    ErrFairTenantQueueFull = errors.New("fair queue tenant capacity reached")
    ErrFairQueueTimeout = errors.New("fair queue timeout: no local slot freed in time")
    ErrFairAccountingUnavailable = errors.New("fair queue shared accounting unavailable")
    errFairWaiterNotReady = errors.New("fair waiter not ready")
)

type fairQueueOptions struct {
    MaxConcurrent int
    MaxQueue int
    MaxPerTenant int
    MaxTenants int
    QueueTimeout time.Duration
    IdentityTTL time.Duration
    Mode string
}

type fairTenant struct {
    ID string
    Weight float64
    PromptTokens int64
    Arrival uint64
}

type fairAccounting interface {
    selectFairTenant(context.Context, []fairTenant) (string, error)
    chargeFairTokens(context.Context, string, int64, float64) error
    liftFairIdle(context.Context, []fairTenant) error
    canonicalFairTenant(string) string
    dispatchFairTenant(context.Context, []fairDispatchCandidate) (fairDispatchResult, error)
}

type fairTenantState struct {
    id string
    tokens int64
    weight float64
    lastSeen time.Time
}

type fairMemoryLedger struct {
    mu sync.Mutex
    tenants map[string]*fairTenantState
    aliases map[string]string
    maxTenants int
    identityTTL time.Duration
    now func() time.Time
    shadowSelection *string
}

type fairLease struct {
    mu sync.Mutex
    tenant string
    weight float64
    ledger fairAccounting
    queue *fairQueue
    prompt int64
    output int64
    closed bool
    dispatched bool
    released bool
    requestID string
}

type fairWaiter struct {
    tenant string
    weight float64
    prompt int64
    result chan error
    lease *fairLease
    arrived uint64
    state fairWaiterState
}

type fairWaiterState uint8

const (
    fairWaiterQueued fairWaiterState = iota
    fairWaiterDispatching
    fairWaiterResolved
)

type fairQueue struct {
    mu sync.Mutex
    sem chan struct{}
    timeout time.Duration
    maxQueue int
    maxPerTenant int
    maxConcurrent int
    identityTTL time.Duration
    mode string
    ledger fairAccounting
    shadow *fairMemoryLedger
    waiters []*fairWaiter
    nextArrival uint64
    dispatching bool
    options fairQueueOptions
    shared map[string]*fairWaiter
    enqueue chan struct{}
    fairWorker *lifecycle.Worker
    closeOnce sync.Once
    closeErr error
}

var fairRequestSequence atomic.Uint64

func newFairRequestID() string {
    var random [8]byte
    if _, err := rand.Read(random[:]); err == nil {
        return fmt.Sprintf("%x-%x", time.Now().UnixNano(), random)
    }
    return fmt.Sprintf("%x-%x", time.Now().UnixNano(), fairRequestSequence.Add(1))
}

func newFairMemoryLedger() *fairMemoryLedger {
    return &fairMemoryLedger{
        tenants: make(map[string]*fairTenantState),
        aliases: make(map[string]string),
        maxTenants: 4096,
        identityTTL: time.Hour,
        now: time.Now,
    }
}

func (l *fairMemoryLedger) canonicalFairTenant(id string) string {
    l.mu.Lock()
    defer l.mu.Unlock()
    return l.canonicalLocked(id)
}

func (l *fairMemoryLedger) add(id string, tokens int64, weight float64) {
    _ = l.chargeFairTokens(context.Background(), id, tokens, weight)
}

func (l *fairMemoryLedger) normalized(id string) float64 {
    l.mu.Lock()
    defer l.mu.Unlock()
    state := l.tenants[l.canonicalLocked(id)]
    if state == nil || state.weight <= 0 {
        return 0
    }
    return float64(state.tokens) / state.weight
}

func (l *fairMemoryLedger) tokens(id string) int64 {
    l.mu.Lock()
    defer l.mu.Unlock()
    state := l.tenants[l.canonicalLocked(id)]
    if state == nil {
        return 0
    }
    return state.tokens
}

func (l *fairMemoryLedger) tenantCount() int {
    l.mu.Lock()
    defer l.mu.Unlock()
    return len(l.tenants)
}

func (l *fairMemoryLedger) selectTenant(ctx context.Context, candidates []string) (string, error) {
    weighted := make([]fairTenant, 0, len(candidates))
    for _, id := range candidates {
        weighted = append(weighted, fairTenant{ID: id, Weight: 1})
    }
    return l.selectFairTenant(ctx, weighted)
}

func (l *fairMemoryLedger) liftIdle(candidates []string) {
    weighted := make([]fairTenant, 0, len(candidates))
    for _, id := range candidates {
        weighted = append(weighted, fairTenant{ID: id, Weight: 1})
    }
    _ = l.liftFairIdle(context.Background(), weighted)
}

type FairLease struct {
    lease *fairLease
}

func (l *FairLease) Release() {
    if l != nil {
        l.lease.release()
    }
}

func (l *FairLease) ObserveOutput(tokens int) {
    if l != nil {
        l.lease.observeOutput(tokens)
    }
}

func (l *FairLease) Close(complete bool) {
    if l != nil {
        l.lease.close(complete)
    }
}

func (q *fairQueue) Acquire(ctx context.Context, tenant string, weight float64, promptTokens int) (*FairLease, error) {
    lease, err := q.acquire(ctx, tenant, weight, promptTokens)
    if err != nil {
        return nil, err
    }
    return &FairLease{lease: lease}, nil
}

func buildFairQueue(cfg *config.ConfigSnapshot) *fairQueue {
    if cfg == nil || cfg.Config.Routing.Mode != "local" || !cfg.Config.Routing.FairQueue.Enabled {
        return nil
    }
    fc := cfg.Config.Routing.FairQueue
    var ledger fairAccounting
    if fc.Mode == "enforced" {
        if fc.Redis.Addr == "" {
            slog.Error("enforced fair dispatch requires shared Redis accounting")
            return newUnavailableFairQueue(fc)
        }
        poolSize := fc.Redis.PoolSize
        if poolSize <= 0 {
            poolSize = 16
        }
        client := redis.NewClient(&redis.Options{Addr: fc.Redis.Addr, Password: fc.Redis.Password, DB: fc.Redis.DB, PoolSize: poolSize})
        prefix := fc.KeyPrefix
        if prefix == "" {
            prefix = "fusion:fair-dispatch"
        }
        ledger = newFairRedisLedger(client, prefix, fc.MaxTenants)
    } else {
        ledger = newFairMemoryLedger()
    }
    return newFairQueue(fairQueueOptions{
        MaxConcurrent: fc.MaxConcurrent,
        MaxQueue: fc.MaxQueue,
        MaxPerTenant: fc.MaxPerTenant,
        MaxTenants: fc.MaxTenants,
        QueueTimeout: fc.QueueTimeout,
        IdentityTTL: fc.IdentityTTL,
        Mode: fc.Mode,
    }, ledger)
}

func newUnavailableFairQueue(fc config.FairQueueConfig) *fairQueue {
    return newFairQueue(fairQueueOptions{
        MaxConcurrent: fc.MaxConcurrent,
        MaxQueue: fc.MaxQueue,
        MaxPerTenant: fc.MaxPerTenant,
        MaxTenants: fc.MaxTenants,
        QueueTimeout: fc.QueueTimeout,
        IdentityTTL: fc.IdentityTTL,
        Mode: fc.Mode,
    }, &unavailableFairAccounting{})
}

type unavailableFairAccounting struct{}

func (*unavailableFairAccounting) canonicalFairTenant(string) string { return "" }
func (*unavailableFairAccounting) selectFairTenant(context.Context, []fairTenant) (string, error) {
    return "", ErrFairAccountingUnavailable
}
func (*unavailableFairAccounting) chargeFairTokens(context.Context, string, int64, float64) error {
    return ErrFairAccountingUnavailable
}
func (*unavailableFairAccounting) liftFairIdle(context.Context, []fairTenant) error {
    return ErrFairAccountingUnavailable
}
func (*unavailableFairAccounting) fairAccountingHealth(context.Context) error {
    return ErrFairAccountingUnavailable
}
func (*unavailableFairAccounting) dispatchFairTenant(context.Context, []fairDispatchCandidate) (fairDispatchResult, error) {
    return fairDispatchResult{}, ErrFairAccountingUnavailable
}

func (q *fairQueue) Close() error {
    q.closeOnce.Do(func() {
        if q.fairWorker != nil {
            q.fairWorker.Stop()
        }
        if closer, ok := q.ledger.(interface{ Close() error }); ok {
            q.closeErr = closer.Close()
        }
        // A closed queue no longer owns gauges — zero them so a hot-reload
        // disable or mode flip never leaves a stale depth reading.
        observability.SetFairQueueGauges("", 0, 0)
    })
    return q.closeErr
}

func fairTenantWeight(weights map[string]float64, tenant string) float64 {
    if weight := weights[tenant]; weight > 0 {
        return weight
    }
    if weight := weights[strings.TrimPrefix(tenant, "tenant:")]; weight > 0 {
        return weight
    }
    return 1
}

func newFairQueue(options fairQueueOptions, ledger fairAccounting) *fairQueue {
    if options.MaxConcurrent <= 0 {
        // Parity with routing.local_priority.max_concurrent default: an
        // enabled fair queue (especially shadow) must not silently clamp
        // local concurrency to 1.
        options.MaxConcurrent = 8
    }
    if options.MaxQueue <= 0 {
        options.MaxQueue = 1024
    }
    if options.MaxPerTenant <= 0 {
        options.MaxPerTenant = 64
    }
    if options.QueueTimeout <= 0 {
        options.QueueTimeout = 30 * time.Second
    }
    if options.Mode == "" {
        options.Mode = "shadow"
    }
    if options.IdentityTTL <= 0 {
        options.IdentityTTL = time.Hour
    }
    if ledger == nil {
        ledger = newFairMemoryLedger()
    }
    if memory, ok := ledger.(*fairMemoryLedger); ok {
        if options.MaxTenants > 0 {
            memory.maxTenants = options.MaxTenants
        }
        memory.identityTTL = options.IdentityTTL
    }
    slog.Info("fair dispatch queue constructed", "mode", options.Mode,
        "max_concurrent", options.MaxConcurrent, "max_queue", options.MaxQueue,
        "max_per_tenant", options.MaxPerTenant, "queue_timeout", options.QueueTimeout)
    q := &fairQueue{
        sem: make(chan struct{}, options.MaxConcurrent),
        timeout: options.QueueTimeout,
        maxQueue: options.MaxQueue,
        maxPerTenant: options.MaxPerTenant,
        maxConcurrent: options.MaxConcurrent,
        identityTTL: options.IdentityTTL,
        mode: options.Mode,
        ledger: ledger,
        shadow: newFairMemoryLedger(),
        options: options,
        shared: make(map[string]*fairWaiter),
        enqueue: make(chan struct{}, 1024),
    }
    q.fairWorker = lifecycle.Start(context.Background(), "fair-dispatch-maintenance", q.maintain)
    return q
}

func (q *fairQueue) maintain(ctx context.Context) {
    interval := q.identityTTL / 4
    if interval < 10*time.Millisecond {
        interval = 10 * time.Millisecond
    }
    if interval > time.Second {
        interval = time.Second
    }
    ticker := time.NewTicker(interval)
    defer ticker.Stop()
    for {
        select {
        case <-ctx.Done():
            return
        case <-ticker.C:
            q.maintenance(ctx)
        case <-q.enqueue:
            q.dispatch()
        }
    }
}

func (q *fairQueue) maintenance(ctx context.Context) {
    switch ledger := q.ledger.(type) {
    case *fairRedisLedger:
        if err := ledger.expire(ctx, q.identityTTL); err != nil && ctx.Err() == nil {
            slog.Error("shared fair maintenance failed", "error", err)
        }
        q.pumpShared(ctx)
    case *fairMemoryLedger:
        q.mu.Lock()
        candidates := q.fairCandidatesLocked()
        q.mu.Unlock()
        if len(candidates) == 0 {
            q.mu.Lock()
            candidates = q.localActiveCandidatesLocked()
            q.mu.Unlock()
        }
        if len(candidates) > 0 {
            if err := ledger.liftFairIdle(ctx, candidates); err != nil && ctx.Err() == nil {
                slog.Error("memory fair idle return failed", "error", err)
            }
        }
        ledger.mu.Lock()
        now := ledger.now()
        active := make(map[string]struct{})
        for _, waiter := range q.waiters {
            active[waiter.tenant] = struct{}{}
        }
        q.mu.Lock()
        for _, waiter := range q.shared {
            active[waiter.tenant] = struct{}{}
        }
        q.mu.Unlock()
        for id, state := range ledger.tenants {
            _, queued := active[id]
            if state.tokens == 0 && !queued && now.Sub(state.lastSeen) >= ledger.identityTTL {
                delete(ledger.tenants, id)
            }
        }
        ledger.mu.Unlock()
    }
}

func (q *fairQueue) localActiveCandidatesLocked() []fairTenant {
    return nil
}

func (q *fairQueue) Occupied() int {
    if ledger, ok := q.ledger.(*fairRedisLedger); ok {
        count, err := ledger.occupied(context.Background())
        if err == nil {
            return count
        }
        slog.Error("shared fair occupied read failed", "error", err)
    }
    return len(q.sem)
}

// publishGauges exports queue depth/occupancy to /metrics (#847). Called on
// dispatch completion and waiter-count transitions; Redis ledgers report the
// shared view. Failures degrade to the local view already logged by the
// readers.
func (q *fairQueue) publishGauges() {
    if q == nil || q.mode != "shadow" && q.mode != "enforced" {
        observability.SetFairQueueGauges("", 0, 0)
        return
    }
    observability.SetFairQueueGauges(q.mode, float64(q.WaiterCount()), float64(q.Occupied()))
}

func (q *fairQueue) WaiterCount() int {
    if ledger, ok := q.ledger.(*fairRedisLedger); ok {
        count, err := ledger.waiters(context.Background())
        if err == nil {
            return count
        }
        slog.Error("shared fair waiter read failed", "error", err)
    }
    q.mu.Lock()
    defer q.mu.Unlock()
    return len(q.waiters)
}

func (q *fairQueue) acquire(ctx context.Context, tenant string, weight float64, promptTokens int) (*fairLease, error) {
    if weight <= 0 {
        weight = 1
    }
    if promptTokens < 0 {
        promptTokens = 0
    }
    tenant = q.ledger.canonicalFairTenant(tenant)
    if q.mode == "enforced" {
        if health, ok := q.ledger.(interface{ fairAccountingHealth(context.Context) error }); ok {
            if err := health.fairAccountingHealth(ctx); err != nil {
                return nil, err
            }
        }
    }
    if redisLedger, ok := q.ledger.(*fairRedisLedger); ok {
        return q.acquireShared(ctx, redisLedger, tenant, weight, promptTokens)
    }
    if q.mode == "shadow" {
        q.mu.Lock()
        if len(q.waiters) == 0 {
            select {
            case q.sem <- struct{}{}:
                lease := &fairLease{tenant: tenant, weight: weight, ledger: q.ledger, queue: q}
                err := lease.dispatch(promptTokens)
                if err != nil {
                    <-q.sem
                }
                q.mu.Unlock()
                return lease, err
            default:
            }
        }
        return q.waitLocked(ctx, tenant, weight, promptTokens)
    }
    q.mu.Lock()
    if len(q.waiters) >= q.maxQueue {
        q.mu.Unlock()
        return nil, ErrFairQueueFull
    }
    tenantWaiters := 0
    for _, existing := range q.waiters {
        if existing.tenant == tenant {
            tenantWaiters++
        }
    }
    if tenantWaiters >= q.maxPerTenant {
        q.mu.Unlock()
        return nil, ErrFairTenantQueueFull
    }
    waiter := &fairWaiter{tenant: tenant, weight: weight, prompt: int64(promptTokens), result: make(chan error, 1)}
    q.nextArrival++
    waiter.arrived = q.nextArrival
    q.waiters = append(q.waiters, waiter)
    select {
    case q.enqueue <- struct{}{}:
    default:
    }
    q.mu.Unlock()
    q.dispatch()
    return q.awaitLocal(ctx, waiter)
}

func (q *fairQueue) awaitLocal(ctx context.Context, waiter *fairWaiter) (*fairLease, error) {
    timer := time.NewTimer(q.timeout)
    defer timer.Stop()
    select {
    case err := <-waiter.result:
        if err != nil {
            return nil, err
        }
        return waiter.lease, nil
    case <-timer.C:
        if q.removeWaiter(waiter) {
            return nil, ErrFairQueueTimeout
        }
        if err := <-waiter.result; err != nil {
            return nil, err
        }
        waiter.lease.release()
        return nil, ErrFairQueueTimeout
    case <-ctx.Done():
        if q.removeWaiter(waiter) {
            return nil, ctx.Err()
        }
        if err := <-waiter.result; err != nil {
            return nil, err
        }
        waiter.lease.release()
        return nil, ctx.Err()
    }
}

func (q *fairQueue) acquireShared(ctx context.Context, ledger *fairRedisLedger, tenant string, weight float64, promptTokens int) (*fairLease, error) {
    waiter, active, err := ledger.acquire(ctx, tenant, weight, int64(promptTokens), q.options)
    if err != nil {
        return nil, err
    }
    lease := &fairLease{tenant: tenant, weight: weight, ledger: ledger, queue: q, prompt: int64(promptTokens), dispatched: true, requestID: waiter.ID}
    if active {
        return lease, nil
    }
    local := &fairWaiter{tenant: tenant, weight: weight, prompt: int64(promptTokens), result: make(chan error, 1), lease: lease}
    q.mu.Lock()
    q.shared[waiter.ID] = local
    q.mu.Unlock()
    q.publishGauges()
    defer func() {
        q.mu.Lock()
        delete(q.shared, waiter.ID)
        q.mu.Unlock()
    }()
    timer := time.NewTimer(q.timeout)
    defer timer.Stop()
    for {
        if err := ledger.claim(ctx, waiter); err == nil {
            return lease, nil
        } else if !errors.Is(err, errFairWaiterNotReady) && !errors.Is(err, context.Canceled) && ctx.Err() == nil {
            // claim wraps transport failures (including context.Canceled from
            // a cancelled call context) as ErrFairAccountingUnavailable, so
            // errors.Is(context.Canceled) cannot see a client cancel. Gate on
            // ctx.Err() too: a cancelled waiter must fall through to the
            // ctx.Done cleanup below, or the Redis-side queue entry leaks
            // until the expiry sweep.
            return nil, err
        }
        select {
        case <-ctx.Done():
            cancelled, cancelErr := ledger.cancel(context.Background(), waiter)
            if cancelErr != nil {
                slog.Error("shared fair cancellation failed", "error", cancelErr)
            }
            if !cancelled {
                _, _ = ledger.release(context.Background(), waiter.ID, q.maxConcurrent)
            }
            return nil, ctx.Err()
        case <-timer.C:
            cancelled, cancelErr := ledger.cancel(context.Background(), waiter)
            if cancelErr != nil {
                slog.Error("shared fair timeout cleanup failed", "error", cancelErr)
            }
            if !cancelled {
                _, _ = ledger.release(context.Background(), waiter.ID, q.maxConcurrent)
            }
            return nil, ErrFairQueueTimeout
        case <-local.result:
            return lease, nil
        case <-time.After(5 * time.Millisecond):
        }
    }
}

func (q *fairQueue) pumpShared(ctx context.Context) {
    ledger, ok := q.ledger.(*fairRedisLedger)
    if !ok {
        return
    }
    waiters, err := ledger.release(ctx, "", q.maxConcurrent)
    if err != nil && ctx.Err() == nil {
        slog.Error("shared fair dispatch pump failed", "error", err)
        return
    }
    for _, waiter := range waiters {
        q.mu.Lock()
        local := q.shared[waiter.ID]
        q.mu.Unlock()
        if local != nil {
            local.result <- nil
        }
    }
}

func (q *fairQueue) wait(ctx context.Context, tenant string, weight float64, promptTokens int) (*fairLease, error) {
    q.mu.Lock()
    defer q.mu.Unlock()
    return q.waitLocked(ctx, tenant, weight, promptTokens)
}

func (q *fairQueue) waitLocked(ctx context.Context, tenant string, weight float64, promptTokens int) (*fairLease, error) {
    if len(q.waiters) >= q.maxQueue {
        q.mu.Unlock()
        return nil, ErrFairQueueFull
    }
    tenantWaiters := 0
    for _, waiter := range q.waiters {
        if waiter.tenant == tenant {
            tenantWaiters++
        }
    }
    if tenantWaiters >= q.maxPerTenant {
        q.mu.Unlock()
        return nil, ErrFairTenantQueueFull
    }
    waiter := &fairWaiter{tenant: tenant, weight: weight, prompt: int64(promptTokens), result: make(chan error, 1)}
    q.nextArrival++
    waiter.arrived = q.nextArrival
    q.waiters = append(q.waiters, waiter)
    q.mu.Unlock()
    q.dispatch()
    timer := time.NewTimer(q.timeout)
    defer timer.Stop()
    select {
    case err := <-waiter.result:
        if err != nil {
            return nil, err
        }
        return waiter.lease, nil
    case <-timer.C:
        if q.removeWaiter(waiter) {
            return nil, ErrFairQueueTimeout
        }
        if err := <-waiter.result; err != nil {
            return nil, err
        }
        waiter.lease.release()
        return nil, ErrFairQueueTimeout
    case <-ctx.Done():
        if q.removeWaiter(waiter) {
            return nil, ctx.Err()
        }
        if err := <-waiter.result; err != nil {
            return nil, err
        }
        waiter.lease.release()
        return nil, ctx.Err()
    }
}
func (q *fairQueue) dispatch() {
    q.mu.Lock()
    if q.dispatching {
        q.mu.Unlock()
        return
    }
    q.dispatching = true
    defer func() {
        q.mu.Lock()
        q.dispatching = false
        pending := len(q.waiters) > 0 && len(q.sem) < cap(q.sem)
        q.mu.Unlock()
        q.publishGauges()
        if pending {
            q.dispatch()
        }
    }()
    for {
        if len(q.waiters) == 0 {
            q.mu.Unlock()
            return
        }
        select {
        case q.sem <- struct{}{}:
        default:
            q.mu.Unlock()
            return
        }
        candidates := q.fairCandidatesLocked()
        if q.mode == "shadow" {
            if ledger, ok := q.ledger.(*fairMemoryLedger); ok {
                shadowSelected, shadowErr := ledger.selectFairTenant(context.Background(), candidates)
                if shadowErr != nil {
                    slog.Error("fair shadow selection failed", "error", shadowErr)
                } else {
                    ledger.shadowSelection = &shadowSelected
                    if shadowSelected != candidates[0].ID {
                        observability.RecordFairShadowDivergence()
                        slog.Debug("fair shadow would reorder local work", "fair_tenant", shadowSelected, "candidate_count", len(candidates))
                    }
                }
            }
        }
        dispatchCandidates := make([]fairDispatchCandidate, 0, len(candidates))
        for _, candidate := range candidates {
            dispatchCandidates = append(dispatchCandidates, fairDispatchCandidate{Arrival: candidate.Arrival, Tenant: candidate.ID, Weight: candidate.Weight, PromptTokens: candidate.PromptTokens})
        }
        if q.mode == "shadow" {
            dispatchCandidates = dispatchCandidates[:1]
        }
        for _, waiter := range q.waiters {
            waiter.state = fairWaiterDispatching
        }
        q.mu.Unlock()
        ctx, cancel := context.WithTimeout(context.Background(), q.timeout)
        var selected fairDispatchResult
        var err error
        if q.mode == "shadow" {
            selected = fairDispatchResult{Arrival: dispatchCandidates[0].Arrival, Tenant: dispatchCandidates[0].Tenant, Weight: dispatchCandidates[0].Weight, PromptTokens: dispatchCandidates[0].PromptTokens}
        } else {
            selected, err = q.ledger.dispatchFairTenant(ctx, dispatchCandidates)
        }
        cancel()
        q.mu.Lock()
        if err != nil {
            for _, waiter := range q.waiters {
                waiter.state = fairWaiterQueued
            }
            waiter := q.waiters[0]
            q.removeWaiterLocked(waiter)
            q.resolveWaiterLocked(waiter, fmt.Errorf("%w: %v", ErrFairAccountingUnavailable, err))
            <-q.sem
            continue
        }
        waiter := q.takeWaiterLocked(selected.Arrival)
        if waiter == nil {
            <-q.sem
            slog.Error("fair accounting selected an unavailable waiter", "arrival", selected.Arrival, "tenant", selected.Tenant)
            for _, queued := range q.waiters {
                queued.state = fairWaiterQueued
            }
            continue
        }
        for _, queued := range q.waiters {
            queued.state = fairWaiterQueued
        }
        lease := &fairLease{tenant: waiter.tenant, weight: waiter.weight, ledger: q.ledger, queue: q, prompt: selected.PromptTokens, dispatched: q.mode != "shadow"}
        if q.mode == "shadow" {
            _ = lease.dispatch(int(selected.PromptTokens))
        }
        q.resolveWaiterLocked(waiter, nil)
        waiter.lease = lease
        slog.Debug("fair dispatch committed waiter", "arrival", waiter.arrived, "tenant", waiter.tenant)
        waiter.result <- nil
    }
}

func (q *fairQueue) takeWaiterLocked(arrival uint64) *fairWaiter {
    for i, waiter := range q.waiters {
        if waiter.arrived == arrival {
            q.waiters = append(q.waiters[:i], q.waiters[i+1:]...)
            waiter.state = fairWaiterResolved
            return waiter
        }
    }
    return nil
}

func (q *fairQueue) removeWaiterLocked(waiter *fairWaiter) bool {
    if waiter.state != fairWaiterQueued {
        return false
    }
    for i, candidate := range q.waiters {
        if candidate == waiter {
            q.waiters = append(q.waiters[:i], q.waiters[i+1:]...)
            waiter.state = fairWaiterResolved
            return true
        }
    }
    return false
}

func (q *fairQueue) resolveWaiterLocked(waiter *fairWaiter, err error) {
    waiter.state = fairWaiterResolved
    if err != nil {
        waiter.result <- err
    }
}

func (q *fairQueue) removeWaiter(waiter *fairWaiter) bool {
    q.mu.Lock()
    defer q.mu.Unlock()
    return q.removeWaiterLocked(waiter)
}

func (q *fairQueue) fairCandidatesLocked() []fairTenant {
    byTenant := make(map[string]fairTenant)
    for _, waiter := range q.waiters {
        if _, exists := byTenant[waiter.tenant]; !exists {
            byTenant[waiter.tenant] = fairTenant{ID: waiter.tenant, Weight: waiter.weight, PromptTokens: waiter.prompt, Arrival: waiter.arrived}
        }
    }
    result := make([]fairTenant, 0, len(byTenant))
    for _, candidate := range byTenant {
        result = append(result, candidate)
    }
    sort.Slice(result, func(i, j int) bool {
        if result[i].Arrival == result[j].Arrival {
            return result[i].ID < result[j].ID
        }
        return result[i].Arrival < result[j].Arrival
    })
    return result
}

func (q *fairQueue) release() {
    select {
    case <-q.sem:
    default:
        slog.Warn("fair queue release on empty semaphore (double release)")
        return
    }
    q.dispatch()
}

func (l *fairLease) release() {
    l.mu.Lock()
    if l.released {
        l.mu.Unlock()
        return
    }
    l.released = true
    l.mu.Unlock()
    l.close(false)
    if redisLedger, ok := l.ledger.(*fairRedisLedger); ok {
        if _, err := redisLedger.release(context.Background(), l.requestID, l.queue.maxConcurrent); err != nil {
            slog.Error("shared fair lease release failed", "error", err, "request_id", l.requestID)
        }
        return
    }
    if l.queue != nil {
        l.queue.release()
    }
}

func (l *fairMemoryLedger) canonicalLocked(id string) string {
    if id == "" {
        return "tenant:anonymous"
    }
    if canonical := l.aliases[id]; canonical != "" {
        return canonical
    }
    if len(id) > 7 && id[:7] == "tenant:" {
        return id
    }
    return "tenant:" + id
}

func (l *fairMemoryLedger) pruneLocked(now time.Time) {
    for id, state := range l.tenants {
        if state.tokens == 0 && now.Sub(state.lastSeen) >= l.identityTTL {
            delete(l.tenants, id)
        }
    }
    for alias, id := range l.aliases {
        if l.tenants[id] == nil {
            delete(l.aliases, alias)
        }
    }
}

func (l *fairMemoryLedger) stateLocked(id string, weight float64, create bool) *fairTenantState {
    canonical := l.canonicalLocked(id)
    if state := l.tenants[canonical]; state != nil {
        if weight > 0 {
            state.weight = weight
        }
        state.lastSeen = l.now()
        return state
    }
    if !create {
        return nil
    }
    l.pruneLocked(l.now())
    if len(l.tenants) >= l.maxTenants {
        slog.Error("fair tenant state cap reached; refusing new identity", "max_tenants", l.maxTenants)
        return nil
    }
    state := &fairTenantState{id: canonical, weight: weight, lastSeen: l.now()}
    if state.weight <= 0 {
        state.weight = 1
    }
    l.tenants[canonical] = state
    return state
}

func (l *fairMemoryLedger) selectFairTenant(ctx context.Context, candidates []fairTenant) (string, error) {
    if err := ctx.Err(); err != nil {
        return "", err
    }
    l.mu.Lock()
    defer l.mu.Unlock()
    if len(candidates) == 0 {
        return "", nil
    }
    weighted := make(map[string]fairTenant, len(candidates))
    for _, candidate := range candidates {
        canonical := l.canonicalLocked(candidate.ID)
        candidate.ID = canonical
        if candidate.Weight <= 0 {
            candidate.Weight = 1
        }
        weighted[canonical] = candidate
    }
    ordered := make([]fairTenant, 0, len(weighted))
    minimum := float64(0)
    first := true
    for _, candidate := range weighted {
        state := l.stateLocked(candidate.ID, candidate.Weight, true)
        if state == nil {
            return "", ErrFairAccountingUnavailable
        }
        normalized := float64(state.tokens) / state.weight
        if first || normalized < minimum {
            minimum, first = normalized, false
        }
        ordered = append(ordered, candidate)
    }
    sort.Slice(ordered, func(i, j int) bool {
        left := float64(l.tenants[ordered[i].ID].tokens) / ordered[i].Weight
        right := float64(l.tenants[ordered[j].ID].tokens) / ordered[j].Weight
        if left == right {
            return ordered[i].Arrival < ordered[j].Arrival
        }
        return left < right
    })
    selected := ordered[0].ID
    if minimum < 0 {
        for _, state := range l.tenants {
            state.tokens -= int64(minimum * state.weight)
        }
    }
    l.tenants[selected].lastSeen = l.now()
    return selected, nil
}

func (l *fairMemoryLedger) chargeFairTokens(ctx context.Context, id string, tokens int64, weight float64) error {
    if err := ctx.Err(); err != nil {
        return err
    }
    if tokens <= 0 {
        return nil
    }
    l.mu.Lock()
    defer l.mu.Unlock()
    state := l.stateLocked(id, weight, true)
    if state == nil {
        return ErrFairAccountingUnavailable
    }
    state.tokens += tokens
    return nil
}

func (l *fairMemoryLedger) liftFairIdle(ctx context.Context, candidates []fairTenant) error {
    if err := ctx.Err(); err != nil {
        return err
    }
    l.mu.Lock()
    defer l.mu.Unlock()
    minimum := 0.0
    first := true
    for _, candidate := range candidates {
        state := l.stateLocked(candidate.ID, candidate.Weight, true)
        if state == nil {
            return ErrFairAccountingUnavailable
        }
        normalized := float64(state.tokens) / state.weight
        if first || normalized < minimum {
            minimum, first = normalized, false
        }
    }
    if first || minimum <= 0 {
        return nil
    }
    for _, state := range l.tenants {
        state.tokens -= int64(minimum * state.weight)
    }
    return nil
}

func (l *fairMemoryLedger) dispatchFairTenant(ctx context.Context, candidates []fairDispatchCandidate) (fairDispatchResult, error) {
    if err := ctx.Err(); err != nil {
        return fairDispatchResult{}, err
    }
    l.mu.Lock()
    defer l.mu.Unlock()
    if len(candidates) == 0 {
        return fairDispatchResult{}, ErrFairAccountingUnavailable
    }
    weighted := make([]fairTenant, 0, len(candidates))
    for _, candidate := range candidates {
        weighted = append(weighted, fairTenant{ID: candidate.Tenant, Weight: candidate.Weight, PromptTokens: candidate.PromptTokens, Arrival: candidate.Arrival})
    }
    byID := make(map[string]fairTenant)
    for _, candidate := range weighted {
        canonical := l.canonicalLocked(candidate.ID)
        candidate.ID = canonical
        if candidate.Weight <= 0 {
            candidate.Weight = 1
        }
        byID[canonical] = candidate
    }
    ordered := make([]fairTenant, 0, len(byID))
    minimum := 0.0
    first := true
    for _, candidate := range byID {
        state := l.stateLocked(candidate.ID, candidate.Weight, true)
        if state == nil {
            return fairDispatchResult{}, ErrFairAccountingUnavailable
        }
        normalized := float64(state.tokens) / state.weight
        if first || normalized < minimum {
            minimum = normalized
            first = false
        }
        ordered = append(ordered, candidate)
    }
    sort.Slice(ordered, func(i, j int) bool {
        left := float64(l.tenants[ordered[i].ID].tokens) / ordered[i].Weight
        right := float64(l.tenants[ordered[j].ID].tokens) / ordered[j].Weight
        if left == right {
            if ordered[i].Arrival == ordered[j].Arrival {
                return ordered[i].ID < ordered[j].ID
            }
            return ordered[i].Arrival < ordered[j].Arrival
        }
        return left < right
    })
    selected := ordered[0]
    if minimum < 0 {
        for _, tenant := range l.tenants {
            tenant.tokens -= int64(minimum * tenant.weight)
        }
    }
    state := l.tenants[selected.ID]
    state.tokens += selected.PromptTokens
    state.lastSeen = l.now()
    return fairDispatchResult{Arrival: selected.Arrival, Tenant: selected.ID, Weight: selected.Weight, PromptTokens: selected.PromptTokens}, nil
}

func (l *fairLease) dispatch(promptTokens int) error {
    l.mu.Lock()
    defer l.mu.Unlock()
    if l.closed || l.dispatched {
        return nil
    }
    if promptTokens < 0 {
        promptTokens = 0
    }
    l.prompt = int64(promptTokens)
    ledger := l.ledger
    if l.queue != nil && l.queue.mode == "shadow" {
        switch current := l.ledger.(type) {
        case *fairMemoryLedger:
            ledger = l.queue.shadow
            l.prompt = 0
        case *fairRedisLedger:
            ledger = current.shadow
            l.prompt = 0
        }
    }
    if err := ledger.chargeFairTokens(context.Background(), l.tenant, l.prompt, l.weight); err != nil {
        slog.Error("fair dispatch prompt accounting failed", "error", err)
        if l.queue != nil && l.queue.mode == "enforced" {
            return ErrFairAccountingUnavailable
        }
        return nil
    }
    l.dispatched = true
    return nil
}

func (l *fairLease) observeOutput(cumulativeTokens int) {
    l.mu.Lock()
    defer l.mu.Unlock()
    if l.closed || cumulativeTokens < 0 || int64(cumulativeTokens) <= l.output {
        return
    }
    delta := int64(cumulativeTokens) - l.output
    l.output = int64(cumulativeTokens)
    ledger := l.ledger
    if l.queue != nil && l.queue.mode == "shadow" {
        switch current := l.ledger.(type) {
        case *fairRedisLedger:
            ledger = current.shadow
        case *fairMemoryLedger:
            ledger = l.queue.shadow
        }
    }
    if err := ledger.chargeFairTokens(context.Background(), l.tenant, delta, l.weight); err != nil {
        slog.Error("fair dispatch output accounting failed", "error", err, "delta_tokens", delta)
    }
}

func (l *fairLease) close(complete bool) {
    l.mu.Lock()
    defer l.mu.Unlock()
    if l.closed {
        return
    }
    l.closed = true
    slog.Info("fair dispatch lease settled", "tenant", l.tenant,
        "prompt_tokens", l.prompt, "output_tokens", l.output, "usage_complete", complete)
}
