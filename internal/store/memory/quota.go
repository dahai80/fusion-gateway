package memory

import (
    "log/slog"
    "sync"
    "time"
)

type QuotaStore struct {
    mu         sync.Mutex
    usage      map[string]float64
    dailyUsage map[string]float64
    dailyDate  map[string]string
    keys       *KeyStore
    nowFn      func() time.Time

    // A2 fix: per-key quota usage (usage/dailyUsage/dailyDate) is the
    // authoritative cumulative-budget source — Check reads q.usage, not the
    // key entry's QuotaUsed. Pre-fix these maps were pure in-memory, so every
    // restart zeroed per-key quota: a BudgetLimit key burned to the limit
    // reset to 0 on reload (billing bypass, same class as F2 for team quota).
    // Deduct mutates the maps on every billed request; persisting through
    // onMutate (full keys.json rewrite) would be write amplification, and
    // keys.json alone is insufficient anyway — BudgetLimit-only keys never
    // write k.QuotaUsed (the Deduct guard below), so their usage lives only in
    // q.usage. A debounced quota.json persists the three maps atomically every
    // keyPersistDebounce, FlushKey drains on shutdown, and SeedUsage restores
    // them on load. Mirrors the F2 team-quota debounce. nil = memory-only.
    // #117: the timer+lock+AfterFunc block is now the shared
    // debouncedPersister (persist_debounce.go), not a per-store copy.
    keyPersist *debouncedPersister
}

const keyPersistDebounce = 2 * time.Second

func NewQuotaStore(keys *KeyStore) *QuotaStore {
    return &QuotaStore{
        usage:      make(map[string]float64),
        dailyUsage: make(map[string]float64),
        dailyDate:  make(map[string]string),
        keys:       keys,
        nowFn:      time.Now,
    }
}

// SetKeyPersist installs the debounced per-key quota persistence callback
// (typically SaveQuota). Called once during store wiring; nil = memory-only.
func (q *QuotaStore) SetKeyPersist(fn func()) {
    if fn == nil {
        q.keyPersist = nil
        return
    }
    q.keyPersist = newDebouncedPersister("quota_key", keyPersistDebounce, fn)
}

// scheduleKeyPersist arms the debounce timer; coalesces a burst of Deduct
// calls into a single atomic quota.json write after keyPersistDebounce.
func (q *QuotaStore) scheduleKeyPersist() {
    q.keyPersist.Schedule()
}

// FlushKey synchronously flushes any pending debounced per-key quota write so
// the last burst of Deduct before shutdown reaches disk. Called on graceful
// shutdown via the store.
func (q *QuotaStore) FlushKey() {
    q.keyPersist.Flush()
}

// SeedUsage restores per-key quota maps from persisted quota.json on startup,
// so Check/Deduct read correct post-restart usage instead of zeroed maps. Also
// syncs each key entry's QuotaUsed/DailyUsed/DailyDate from the authoritative
// maps so admin display is fresh before the first post-restart request.
func (q *QuotaStore) SeedUsage(usage, dailyUsage map[string]float64, dailyDate map[string]string) {
    q.mu.Lock()
    for k, v := range usage {
        q.usage[k] = v
    }
    for k, v := range dailyUsage {
        q.dailyUsage[k] = v
    }
    for k, v := range dailyDate {
        q.dailyDate[k] = v
    }
    q.mu.Unlock()
    // sync key entries for display consistency (best-effort; missing keys
    // skip). B1 (audit): writes go through KeyStore.UpdateUsage so the entry
    // fields are touched under keys.mu, not on a pointer the store hands out.
    for name, used := range usage {
        k, err := q.keys.Get(name)
        if err != nil {
            continue
        }
        remaining := k.QuotaRemaining
        if k.QuotaLimit > 0 {
            remaining = k.QuotaLimit - used
        }
        du, ok := dailyUsage[name]
        if !ok {
            du = k.DailyUsed
        }
        dd, ok := dailyDate[name]
        if !ok {
            dd = k.DailyDate
        }
        q.keys.UpdateUsage(name, used, remaining, du, dd)
    }
}

// SnapshotQuota returns copies of the three quota maps for atomic persistence.
// Called by Persister.SaveQuota under the persister's writer.
func (q *QuotaStore) SnapshotQuota() (usage, dailyUsage map[string]float64, dailyDate map[string]string) {
    q.mu.Lock()
    defer q.mu.Unlock()
    usage = make(map[string]float64, len(q.usage))
    for k, v := range q.usage {
        usage[k] = v
    }
    dailyUsage = make(map[string]float64, len(q.dailyUsage))
    for k, v := range q.dailyUsage {
        dailyUsage[k] = v
    }
    dailyDate = make(map[string]string, len(q.dailyDate))
    for k, v := range q.dailyDate {
        dailyDate[k] = v
    }
    return usage, dailyUsage, dailyDate
}

func (q *QuotaStore) today() string {
    return q.nowFn().Format("2006-01-02")
}

func (q *QuotaStore) rolloverLocked(keyName, today string) {
    if q.dailyDate[keyName] != today {
        q.dailyUsage[keyName] = 0
        q.dailyDate[keyName] = today
    }
}

func (q *QuotaStore) Check(keyName string) (used, limit float64, exceeded bool, err error) {
    q.mu.Lock()
    defer q.mu.Unlock()

    k, err := q.keys.Get(keyName)
    if err != nil {
        // #779: a config-stamped key (e.g. site-bff) that was never used has
        // no KeyStore entry — that is a normal first-use state, not a store
        // outage. Usage is still tracked by Deduct (keyed by name regardless),
        // so report the recorded usage with no limit and let the budget gate
        // pass; returning the error here made BudgetBlock fail-closed and
        // 503'd every request for a freshly budgeted key.
        used = q.usage[keyName]
        return used, 0, false, nil
    }

    limit = k.BudgetLimit
    if limit <= 0 {
        limit = k.QuotaLimit
    }
    used = q.usage[keyName]
    exceeded = limit > 0 && used >= limit
    if exceeded {
        slog.Warn("quota exceeded: cumulative budget",
            "key", keyName,
            "used", used,
            "limit", limit,
        )
        return used, limit, exceeded, nil
    }

    today := q.today()
    q.rolloverLocked(keyName, today)
    dailyLimit := k.DailyBudgetLimit
    dailyUsed := q.dailyUsage[keyName]
    k.DailyUsed = dailyUsed
    k.DailyDate = q.dailyDate[keyName]
    if dailyLimit > 0 && dailyUsed >= dailyLimit {
        exceeded = true
        slog.Warn("quota exceeded: daily budget",
            "key", keyName,
            "daily_used", dailyUsed,
            "daily_limit", dailyLimit,
            "date", today,
        )
    }
    return used, limit, exceeded, nil
}

func (q *QuotaStore) Deduct(keyName string, amount float64) error {
    q.mu.Lock()

    q.usage[keyName] += amount
    today := q.today()
    q.rolloverLocked(keyName, today)
    q.dailyUsage[keyName] += amount

    k, err := q.keys.Get(keyName)
    if err != nil {
        q.mu.Unlock()
        // A2: still persist the authoritative usage maps even for an unknown
        // key (the map is keyed by name regardless of the entry existing).
        q.scheduleKeyPersist()
        return nil
    }
    quotaUsed := q.usage[keyName]
    quotaRemaining := k.QuotaRemaining
    if k.QuotaLimit > 0 {
        quotaUsed = q.usage[keyName]
        quotaRemaining = k.QuotaLimit - quotaUsed
    }
    dailyUsed := q.dailyUsage[keyName]
    dailyDate := q.dailyDate[keyName]
    // B1 (audit): entry fields written under keys.mu via the accessor, not on
    // a raw pointer shared with admin serialization / auth reads.
    q.keys.UpdateUsage(keyName, quotaUsed, quotaRemaining, dailyUsed, dailyDate)
    q.mu.Unlock()
    // A2: debounced persist of the authoritative quota maps (outside the lock
    // to avoid holding q.mu across the timer bookkeeping).
    q.scheduleKeyPersist()
    return nil
}

func (q *QuotaStore) GetUsage(keyName string) float64 {
    q.mu.Lock()
    defer q.mu.Unlock()
    return q.usage[keyName]
}

func (q *QuotaStore) SetUsage(keyName string, amount float64) {
    q.mu.Lock()
    defer q.mu.Unlock()
    q.usage[keyName] = amount
}

func (q *QuotaStore) DailyUsage(keyName string) (used float64, date string) {
    q.mu.Lock()
    defer q.mu.Unlock()
    today := q.today()
    q.rolloverLocked(keyName, today)
    return q.dailyUsage[keyName], q.dailyDate[keyName]
}

// ReclaimKey drops a deleted key's entries from the per-key quota maps
// (usage/dailyUsage/dailyDate). EI5: DeleteKey previously removed the key entry
// but left its quota usage behind forever — long-running deployments that
// frequently create+delete keys (team churn, temporary keys) accumulated dead
// entries: unbounded map growth, SnapshotQuota copied them every persist, and
// SaveQuota serialized a growing blob. Called from MemoryStore.DeleteKey AFTER
// the key entry is gone (so an already-missing key still reclaims its orphaned
// quota entries — the maps are keyed by name regardless of entry existence).
// Schedules a persist so quota.json drops the reclaimed key too.
func (q *QuotaStore) ReclaimKey(keyName string) {
    q.mu.Lock()
    _, hadUsage := q.usage[keyName]
    _, hadDailyUsage := q.dailyUsage[keyName]
    _, hadDailyDate := q.dailyDate[keyName]
    delete(q.usage, keyName)
    delete(q.dailyUsage, keyName)
    delete(q.dailyDate, keyName)
    q.mu.Unlock()
    if hadUsage || hadDailyUsage || hadDailyDate {
        slog.Info("quota maps reclaimed for deleted key", "key", keyName)
        q.scheduleKeyPersist()
    }
}

// pruneUnknownStaleLocked drops quota entries for key names that (a) have no
// entry in the KeyStore and (b) were last touched before the cutoff. #170:
// Deduct deliberately persists usage for unknown key names (A2), so arbitrary
// key names hitting Deduct (auth-layer derivatives, probes) accumulated in
// usage/dailyUsage/dailyDate forever — ReclaimKey only runs on real key
// deletion. Aging uses dailyDate (refreshed on every rollover, i.e. every
// billed day), so entries not seen for the grace period are safe to drop.
// Caller must hold q.mu.
func (q *QuotaStore) pruneUnknownStaleLocked(cutoff time.Time) (pruned int) {
    for name, date := range q.dailyDate {
        if _, err := q.keys.Get(name); err == nil {
            continue
        }
        last, err := time.ParseInLocation("2006-01-02", date, time.Local)
        if err != nil || last.After(cutoff) {
            continue
        }
        delete(q.usage, name)
        delete(q.dailyUsage, name)
        delete(q.dailyDate, name)
        pruned++
    }
    return pruned
}

// PruneUnknownStale sweeps the per-key quota maps for unknown-key entries that
// have been idle for more than the given duration and drops them (#170).
// Called on startup (after SeedUsage) and on shutdown (FlushKey path) — low
// frequency, bounded work. Returns the number of pruned entries.
func (q *QuotaStore) PruneUnknownStale(idle time.Time) int {
    q.mu.Lock()
    pruned := q.pruneUnknownStaleLocked(idle)
    q.mu.Unlock()
    if pruned > 0 {
        slog.Info("pruned stale unknown-key quota entries",
            "pruned", pruned,
            "idle_since", idle.Format("2006-01-02"),
        )
        q.scheduleKeyPersist()
    }
    return pruned
}
