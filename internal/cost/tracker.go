package cost

import (
    "encoding/json"
    "log/slog"
    "os"
    "sync"
    "time"
)

type UsageRecord struct {
    Timestamp        time.Time `json:"timestamp"`
    KeyName          string    `json:"key_name"`
    Backend          string    `json:"backend"`
    Model            string    `json:"model"`
    PromptTokens     int       `json:"prompt_tokens"`
    CompletionTokens int       `json:"completion_tokens"`
    TotalTokens      int       `json:"total_tokens"`
    CostUSD          float64   `json:"cost_usd"`
    // BillableUSD (#633) is the rate-plan amount: total tokens x the single
    // list price (billing.list_price_per_1k_tokens_usd), snapshotted at
    // record time. Distinct from CostUSD (real per-model cost telemetry) —
    // governance reads the delta as margin. 0 while billing disabled.
    BillableUSD      float64   `json:"billable_usd,omitempty"`
    // TrafficFeatures (#752): prompt-corpus + repetition signals for the
    // local-first data flywheel. Populated by the chat planes; nil-safe —
    // omitted for embedding/rerank records.
    Traffic *TrafficFeatures `json:"traffic,omitempty"`
    // Task (#790): optional work-item attribution from a trusted upstream.
    // Nil = the call lands in the unattributed bucket (countable, never
    // guessed via prompt hash or text similarity — plan §2).
    Task *TaskContext `json:"task,omitempty"`
}

// TaskContext (#790) mirrors the task-efficiency plan §2 vocabulary and the
// fusion-bench schema field names: one independently acceptable deliverable
// is a work item; a retry/rework carries the same WorkItemID with a new
// AttemptID; Arm labels an A/B experiment branch.
type TaskContext struct {
    WorkItemID string `json:"work_item_id"`
    AttemptID  string `json:"attempt_id,omitempty"`
    Arm        string `json:"arm,omitempty"`
}

// usageSig (#790) is the idempotency fingerprint of one accounted call:
// the same idempotency key with the same signature is a duplicate delivery
// (account once); with a different signature it is a ledger conflict
// (quarantine — do not silently merge).
type usageSig struct {
    keyName    string
    model      string
    inTokens   int
    outTokens  int
}

// TrafficFeatures (#752) mirrors the traffic-shape dimensions persisted on
// fg_request_logs: prompt identity, length bucket, request params, session
// anchor, and the prefix-overlap ratio (negative = no session history).
type TrafficFeatures struct {
    PromptSHA256  string  `json:"prompt_sha256,omitempty"`
    LengthBucket  string  `json:"length_bucket,omitempty"`
    MaxTokens     int     `json:"max_tokens,omitempty"`
    Temperature   float64 `json:"temperature,omitempty"`
    Stream        bool    `json:"stream,omitempty"`
    ToolsCount    int     `json:"tools_count,omitempty"`
    SessionID     string  `json:"session_id,omitempty"`
    PrefixOverlap float64 `json:"prefix_overlap"`
}

type Tracker struct {
    mu          sync.RWMutex
    records     []UsageRecord
    maxRecords  int
    totalCost   float64
    markup      float64
    keyMarkups map[string]float64
    // billing plane (#633): one list price per 1K tokens, hot-synced from the
    // config snapshot on the request path (same mechanism as SyncConfigMarkup).
    billEnabled bool
    billPer1K   float64
    totalBillable float64
    // #790 task-accounting plane: idempotent ledger keyed by the caller's
    // idempotency key. Same key + same usage = duplicate delivery, accounted
    // once; same key + different usage = quarantined (alerted, not merged).
    idemSeen      map[string]usageSig
    duplicates    int64
    quarantined   []UsageRecord
}

func NewTracker(maxRecords int) *Tracker {
    if maxRecords <= 0 {
        maxRecords = 10000
    }
    return &Tracker{
        records:     make([]UsageRecord, 0, maxRecords),
        maxRecords:  maxRecords,
        keyMarkups:  make(map[string]float64),
        idemSeen:    make(map[string]usageSig),
    }
}

// idemCap bounds the idempotency window (#790): ~100k recent keys. At the
// cap the ledger stops admitting NEW keys (those deliveries account
// normally) and warns — dedup coverage is then partial, which attribution
// reporting must treat as a disclosed denominator, never hide.
const idemCap = 100000

func (t *Tracker) Record(keyName, backend, model string, promptTokens, completionTokens int) {
    t.RecordAndReturn(keyName, backend, model, promptTokens, completionTokens)
}

// RecordAndReturn is #159's variant: it records the usage AND returns the
// billed USD cost so the caller can deduct it from the per-key and per-tenant
// quota counters. Without this the gateway metered cost (for the /v1/cost
// dashboard) but never decremented the budget — BudgetBlock only checked at
// request start, so a key could spend past its cap within a single check
// window. The deduction is best-effort: a store error is logged, not surfaced,
// because the inference response is already delivered.
func (t *Tracker) RecordAndReturn(keyName, backend, model string, promptTokens, completionTokens int) float64 {
    return t.RecordWithTraffic(keyName, backend, model, promptTokens, completionTokens, nil)
}

// RecordWithTraffic (#752) records usage with the traffic-shape feature set
// attached to the in-memory record (surfaced via /v1/cost and the admin logs
// plane). tf may be nil (embedding/rerank, or traffic features unavailable).
func (t *Tracker) RecordWithTraffic(keyName, backend, model string, promptTokens, completionTokens int, tf *TrafficFeatures) float64 {
    return t.RecordWithTask(keyName, backend, model, promptTokens, completionTokens, tf, nil, "")
}

// RecordWithTask (#790) is the task-accounting entry point: task carries the
// trusted-upstream work-item attribution (nil = unattributed), idemKey the
// caller's idempotency key ("" = no dedup). Idempotency semantics:
//   - same key, same usage signature → duplicate delivery: accounted ONCE
//     (returns 0 so the caller's quota deduction skips the replay too)
//   - same key, different usage → ledger conflict: the record goes to the
//     quarantine ring with a WARN alert, never silently merged
func (t *Tracker) RecordWithTask(keyName, backend, model string, promptTokens, completionTokens int, tf *TrafficFeatures, task *TaskContext, idemKey string) float64 {
    if idemKey != "" {
        t.mu.Lock()
        sig := usageSig{keyName: keyName, model: model, inTokens: promptTokens, outTokens: completionTokens}
        prev, seen := t.idemSeen[idemKey]
        switch {
        case !seen:
            if len(t.idemSeen) >= idemCap {
                // Bounded window: log loudly, account normally. Partial dedup
                // coverage is disclosed via the attribution reporting, never hidden.
                slog.Warn("task idempotency window full, accounting without dedup",
                    "idempotency_key", idemKey, "cap", idemCap)
            } else {
                t.idemSeen[idemKey] = sig
            }
            t.mu.Unlock()
        case prev == sig:
            t.duplicates++
            t.mu.Unlock()
            slog.Info("task accounting duplicate delivery accounted once",
                "idempotency_key", idemKey, "key", keyName, "duplicates_total", t.duplicates)
            return 0
        default:
            t.duplicates++
            q := UsageRecord{
                Timestamp:        time.Now(),
                KeyName:          keyName,
                Backend:          backend,
                Model:            model,
                PromptTokens:     promptTokens,
                CompletionTokens: completionTokens,
                TotalTokens:      promptTokens + completionTokens,
                Task:             task,
            }
            t.quarantined = append(t.quarantined, q)
            if len(t.quarantined) > 1000 {
                t.quarantined = t.quarantined[len(t.quarantined)-1000:]
            }
            t.mu.Unlock()
            slog.Warn("task accounting idempotency conflict quarantined",
                "idempotency_key", idemKey, "key", keyName,
                "first_usage", []int{prev.inTokens, prev.outTokens},
                "conflict_usage", []int{promptTokens, completionTokens})
            return 0
        }
    }
    return t.recordLocked(keyName, backend, model, promptTokens, completionTokens, tf, task)
}

// recordLocked is the accounting hot path shared by every entry point.
func (t *Tracker) recordLocked(keyName, backend, model string, promptTokens, completionTokens int, tf *TrafficFeatures, task *TaskContext) float64 {
    baseCost := CalculateCost(model, promptTokens, completionTokens)
    billedCost := t.applyMarkup(keyName, baseCost)
    rec := UsageRecord{
        Timestamp:        time.Now(),
        KeyName:          keyName,
        Backend:          backend,
        Model:            model,
        PromptTokens:     promptTokens,
        CompletionTokens: completionTokens,
        TotalTokens:      promptTokens + completionTokens,
        CostUSD:          billedCost,
        Traffic:          tf,
        Task:             task,
    }

    t.mu.Lock()
    defer t.mu.Unlock()

    // #633: apply the rate-plan list price (hot-synced from config).
    if t.billEnabled && t.billPer1K > 0 {
        rec.BillableUSD = float64(rec.TotalTokens) / 1000.0 * t.billPer1K
        t.totalBillable += rec.BillableUSD
    }
    t.totalCost += billedCost
    t.records = append(t.records, rec)
    if len(t.records) > t.maxRecords {
        // B9 fix: copy to new slice to release old underlying array for GC
        trimmed := make([]UsageRecord, t.maxRecords)
        copy(trimmed, t.records[len(t.records)-t.maxRecords:])
        t.records = trimmed
    }

    slog.Debug("cost recorded",
        "key", keyName,
        "backend", backend,
        "model", model,
        "base_cost", baseCost,
        "billed_cost", billedCost,
        "total_cost_usd", t.totalCost,
    )
    return billedCost
}

func (t *Tracker) applyMarkup(keyName string, baseCost float64) float64 {
    t.mu.RLock()
    defer t.mu.RUnlock()
    multiplier := 1.0 + t.markup
    if km, ok := t.keyMarkups[keyName]; ok {
        multiplier = 1.0 + km
    }
    return baseCost * multiplier
}

func (t *Tracker) SetGlobalMarkup(markup float64) {
    t.mu.Lock()
    defer t.mu.Unlock()
    t.markup = markup
    slog.Info("global cost markup set", "markup", markup)
}

// SyncConfigMarkup propagates the config file's cost_markup section into the
// tracker (#172). Before this the admin PUT wrote YAML that nothing read at
// runtime: markup stayed 0 in production and the knob had no effect. Called
// from the request path (recordAndCharge) with the live ConfigSnapshot, so
// hot-reloaded config takes effect on the next billed request without extra
// reload wiring. Enabled=false means multiplier 1.0 (markup 0).
func (t *Tracker) SyncConfigMarkup(enabled bool, globalMarkup float64) {
    m := 0.0
    if enabled {
        m = globalMarkup
    }
    t.mu.Lock()
    if t.markup != m {
        slog.Info("global cost markup synced from config", "markup", m, "enabled", enabled)
        t.markup = m
    }
    t.mu.Unlock()
}

// SyncConfigBilling propagates the rate-plan plane (#633) into the tracker:
// one list price per 1K tokens applied to every model's usage. Called from
// the request path with the live snapshot — an Owner price edit + reload
// takes effect on the next billed request. Disabled = BillableUSD stays 0.
func (t *Tracker) SyncConfigBilling(enabled bool, listPer1K float64) {
    t.mu.Lock()
    changed := t.billEnabled != enabled || t.billPer1K != listPer1K
    if changed {
        slog.Info("billing rate plan synced from config (#633)",
            "enabled", enabled, "list_price_per_1k_usd", listPer1K)
        t.billEnabled = enabled
        t.billPer1K = listPer1K
    }
    t.mu.Unlock()
}

func (t *Tracker) SetKeyMarkup(keyName string, markup float64) {
    t.mu.Lock()
    defer t.mu.Unlock()
    if markup <= 0 {
        // Zero/negative markup clears the entry so churned keys don't
        // accumulate forever (#166).
        delete(t.keyMarkups, keyName)
    } else {
        t.keyMarkups[keyName] = markup
    }
    slog.Info("key cost markup set", "key", keyName, "markup", markup)
}

// DeleteKeyMarkup removes the per-key markup entry when a key is deleted,
// keeping keyMarkups bounded over long-running deployments (#166). Falls
// back to the global markup automatically since applyMarkup misses the key.
func (t *Tracker) DeleteKeyMarkup(keyName string) {
    t.mu.Lock()
    defer t.mu.Unlock()
    delete(t.keyMarkups, keyName)
}

func (t *Tracker) GetMarkup(keyName string) float64 {
    t.mu.RLock()
    defer t.mu.RUnlock()
    if km, ok := t.keyMarkups[keyName]; ok {
        return km
    }
    return t.markup
}

type CostSummary struct {
    TotalCostUSD  float64           `json:"total_cost_usd"`
    ByKey         map[string]float64 `json:"by_key"`
    ByBackend     map[string]float64 `json:"by_backend"`
    ByModel       map[string]float64 `json:"by_model"`
    TotalTokens   int               `json:"total_tokens"`
    TotalRequests int               `json:"total_requests"`
    // #633: rate-plan amounts (billable vs cost = margin in reports).
    TotalBillableUSD float64           `json:"total_billable_usd,omitempty"`
    ByKeyBillable    map[string]float64 `json:"by_key_billable,omitempty"`
    // #790 task accounting: attribution split + idempotency outcomes. The
    // unattributed count is the disclosed denominator for the ≥99%
    // attribution-rate target — queryable, never inferred away.
    TaskAttributed   int64 `json:"task_attributed_requests"`
    TaskUnattributed int64 `json:"task_unattributed_requests"`
    TaskDuplicates   int64 `json:"task_duplicates_skipped"`
    TaskQuarantined  int64 `json:"task_quarantined"`
}

func (t *Tracker) Summary() *CostSummary {
    t.mu.RLock()
    defer t.mu.RUnlock()

    s := &CostSummary{
        TotalCostUSD:  t.totalCost,
        ByKey:         make(map[string]float64),
        ByBackend:     make(map[string]float64),
        ByModel:       make(map[string]float64),
        TotalTokens:   0,
        TotalRequests: len(t.records),
        TotalBillableUSD: t.totalBillable,
        ByKeyBillable:    make(map[string]float64),
    }

    for _, r := range t.records {
        s.ByKey[r.KeyName] += r.CostUSD
        s.ByBackend[r.Backend] += r.CostUSD
        s.ByModel[r.Model] += r.CostUSD
        s.TotalTokens += r.TotalTokens
        if r.Task != nil && r.Task.WorkItemID != "" {
            s.TaskAttributed++
        } else {
            s.TaskUnattributed++
        }
        if r.BillableUSD > 0 {
            s.ByKeyBillable[r.KeyName] += r.BillableUSD
        }
    }
    s.TaskDuplicates = t.duplicates
    s.TaskQuarantined = int64(len(t.quarantined))

    return s
}

func (t *Tracker) SummaryByKey(keyName string) *CostSummary {
    t.mu.RLock()
    defer t.mu.RUnlock()

    s := &CostSummary{
        ByKey:         make(map[string]float64),
        ByBackend:     make(map[string]float64),
        ByModel:       make(map[string]float64),
        ByKeyBillable: make(map[string]float64),
    }

    for _, r := range t.records {
        if r.KeyName != keyName {
            continue
        }
        s.TotalCostUSD += r.CostUSD
        s.ByKey[r.KeyName] += r.CostUSD
        s.ByBackend[r.Backend] += r.CostUSD
        s.ByModel[r.Model] += r.CostUSD
        s.TotalTokens += r.TotalTokens
        s.TotalRequests++
        if r.BillableUSD > 0 {
            s.TotalBillableUSD += r.BillableUSD
            s.ByKeyBillable[r.KeyName] += r.BillableUSD
        }
    }

    return s
}

// ledgerFilter matches the #628 report filters: empty keyName = all keys;
// zero since/until = unbounded on that side.
func ledgerFilter(r UsageRecord, keyName string, since, until time.Time) bool {
    if keyName != "" && r.KeyName != keyName {
        return false
    }
    if !since.IsZero() && r.Timestamp.Before(since) {
        return false
    }
    if !until.IsZero() && r.Timestamp.After(until) {
        return false
    }
    return true
}

// Ledger (#628 ask 1) is the per-call read API behind /v1/usage/report:
// filtered by key + time range, timestamp-ascending, paginated. Returns the
// page and the TOTAL matching count (for the site's pager). Reads the same
// ring the summary aggregates, so a ledger plus WindowSummary for the same
// window reconciles with SummaryByKey.
func (t *Tracker) Ledger(keyName string, since, until time.Time, offset, limit int) ([]UsageRecord, int) {
    t.mu.RLock()
    defer t.mu.RUnlock()

    matched := make([]UsageRecord, 0, len(t.records))
    for _, r := range t.records {
        if ledgerFilter(r, keyName, since, until) {
            matched = append(matched, r)
        }
    }
    total := len(matched)
    if offset < 0 {
        offset = 0
    }
    if offset >= total {
        return []UsageRecord{}, total
    }
    if limit <= 0 {
        limit = 100
    }
    end := offset + limit
    if end > total {
        end = total
    }
    return matched[offset:end], total
}

// WindowSummary (#628 ask 1) aggregates the same filter as Ledger so the
// usage page can render the table AND the totals that reconcile with
// /v1/cost for the same period.
func (t *Tracker) WindowSummary(keyName string, since, until time.Time) *CostSummary {
    t.mu.RLock()
    defer t.mu.RUnlock()

    s := &CostSummary{
        ByKey:         make(map[string]float64),
        ByBackend:     make(map[string]float64),
        ByModel:       make(map[string]float64),
        ByKeyBillable: make(map[string]float64),
    }
    for _, r := range t.records {
        if !ledgerFilter(r, keyName, since, until) {
            continue
        }
        s.TotalCostUSD += r.CostUSD
        s.ByKey[r.KeyName] += r.CostUSD
        s.ByBackend[r.Backend] += r.CostUSD
        s.ByModel[r.Model] += r.CostUSD
        s.TotalTokens += r.TotalTokens
        s.TotalRequests++
        if r.BillableUSD > 0 {
            s.TotalBillableUSD += r.BillableUSD
            s.ByKeyBillable[r.KeyName] += r.BillableUSD
        }
    }
    return s
}

func (t *Tracker) ExportJSON(path string) error {
    t.mu.RLock()
    defer t.mu.RUnlock()

    data, err := json.MarshalIndent(t.records, "", "  ")
    if err != nil {
        return err
    }
    return os.WriteFile(path, data, 0644)
}
