package server

// Task budget ledger (gateway#822): per-task (work-item) token/cost
// accumulation with a soft-warn (X-Fusion-Budget-State: warn, advisor-tier
// auto-upgrade suppressed) and a hard cutoff (reject_402 | fallback_local |
// warn_only). Scoped to trusted task attribution only — X-Fusion-Work-Item
// honored from master key / correlation.trusted_task_keys via the #790
// taskContextForSink gate; untrusted or absent task ids are a no-op (no
// implicit per-IP accounting). Counters are in-memory (TTL + cap bounded);
// durable per-request accounting already rides fg_request_logs (the
// correlation columns carry work_item_id + tokens + cost), so the debounced
// flush is a log/ops-event projection, not a correctness dependency.

import (
    "context"
    "crypto/sha256"
    "fmt"
    "log/slog"
    "net/http"
    "sync"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/middleware"
    "github.com/fusion-gateway/fusion-gateway/internal/ops"
    "github.com/fusion-gateway/fusion-gateway/internal/router"
)

// budgetHeaderState / budgetHeaderRemaining: the response contract for a
// soft-budget task. State is "warn" (never "ok" — silence = plenty).
const (
    budgetHeaderState     = "X-Fusion-Budget-State"
    budgetHeaderRemaining = "X-Fusion-Budget-Remaining"
)

type taskBudgetEntry struct {
    inputTokens  int64
    outputTokens int64
    costUSD      float64
    lastSeen     time.Time
    softNotified bool
    hardNotified bool
}

// TaskBudgetSpend is one flushed task's cumulative spend projection.
type TaskBudgetSpend struct {
    TaskID       string  `json:"task_id"`
    InputTokens  int64   `json:"input_tokens"`
    OutputTokens int64   `json:"output_tokens"`
    CostUSD      float64 `json:"cost_usd"`
    Ratio        float64 `json:"ratio"`
    State        string  `json:"state"`
}

type taskBudgetState struct {
    ratio        float64
    soft         bool
    hard         bool
    softEdge     bool
    hardEdge     bool
    remainTokens int64 // -1 = no token ceiling
    remainCost   float64
}

// TaskBudgetLedger is the bounded in-memory task spend accumulator.
type TaskBudgetLedger struct {
    mu      sync.Mutex
    entries map[string]*taskBudgetEntry
    ttl     time.Duration
    maxTasks int
    flushEvery time.Duration
    flushTimer *time.Timer
    dirty  map[string]struct{}
    flush  func([]TaskBudgetSpend)
    now    func() time.Time
}

// NewTaskBudgetLedger builds the ledger. ttl <= 0 disables idle eviction,
// maxTasks <= 0 disables the cap, flushEvery <= 0 disables the debounced
// flush projection. The ledger exists even when routing.task_budget is
// disabled (zero cost until first Add) so hot-reload can enable the feature
// without a restart (G1-G4 lesson: startup features need a reload path).
func NewTaskBudgetLedger(ttl time.Duration, maxTasks int, flushEvery time.Duration, flush func([]TaskBudgetSpend)) *TaskBudgetLedger {
    l := &TaskBudgetLedger{
        entries:    make(map[string]*taskBudgetEntry),
        ttl:        ttl,
        maxTasks:   maxTasks,
        flushEvery: flushEvery,
        dirty:      make(map[string]struct{}),
        flush:      flush,
        now:        time.Now,
    }
    return l
}

// budgetRatio computes the task's spend ratio against the active ceilings
// (max of token ratio and cost ratio; inactive ceiling contributes 0).
func budgetRatio(e *taskBudgetEntry, maxTokens int64, maxCost float64) (float64, int64, float64) {
    ratio := 0.0
    remainTokens := int64(-1)
    remainCost := -1.0
    if maxTokens > 0 {
        total := e.inputTokens + e.outputTokens
        ratio = float64(total) / float64(maxTokens)
        remainTokens = maxTokens - total
        if remainTokens < 0 {
            remainTokens = 0
        }
    }
    if maxCost > 0 {
        costRatio := e.costUSD / maxCost
        if costRatio > ratio {
            ratio = costRatio
        }
        remainCost = maxCost - e.costUSD
        if remainCost < 0 {
            remainCost = 0
        }
    }
    return ratio, remainTokens, remainCost
}

// check returns the task's current budget state (read-only, admit-time).
// Absent task = zero state (ratio 0, no edges).
func (l *TaskBudgetLedger) check(taskID string, maxTokens int64, maxCost, softRatio float64) taskBudgetState {
    l.mu.Lock()
    defer l.mu.Unlock()
    e, ok := l.entries[taskID]
    if !ok {
        return taskBudgetState{remainTokens: -1, remainCost: -1}
    }
    ratio, remainTokens, remainCost := budgetRatio(e, maxTokens, maxCost)
    return taskBudgetState{
        ratio:        ratio,
        soft:         ratio >= softRatio,
        hard:         ratio >= 1.0,
        softEdge:     ratio >= softRatio && !e.softNotified,
        hardEdge:     ratio >= 1.0 && !e.hardNotified,
        remainTokens: remainTokens,
        remainCost:   remainCost,
    }
}

// add accumulates one accounted call and returns the post-add state. Edge
// flags (softEdge/hardEdge) fire once per crossing for the ops-event trace.
func (l *TaskBudgetLedger) add(taskID string, inTok, outTok int64, costUSD float64, maxTokens int64, maxCost, softRatio float64) taskBudgetState {
    now := l.now()
    l.mu.Lock()
    e := l.entries[taskID]
    if e == nil {
        l.evictLocked(now)
        e = &taskBudgetEntry{}
        l.entries[taskID] = e
    }
    e.inputTokens += inTok
    e.outputTokens += outTok
    e.costUSD += costUSD
    e.lastSeen = now
    ratio, remainTokens, remainCost := budgetRatio(e, maxTokens, maxCost)
    st := taskBudgetState{
        ratio:        ratio,
        soft:         ratio >= softRatio,
        hard:         ratio >= 1.0,
        softEdge:     ratio >= softRatio && !e.softNotified,
        hardEdge:     ratio >= 1.0 && !e.hardNotified,
        remainTokens: remainTokens,
        remainCost:   remainCost,
    }
    if st.softEdge {
        e.softNotified = true
    }
    if st.hardEdge {
        e.hardNotified = true
    }
    if l.flushEvery > 0 {
        if len(l.dirty) == 0 {
            timer := l.flushTimer
            l.flushTimer = time.AfterFunc(l.flushEvery, l.flushDirty)
            if timer != nil {
                timer.Stop()
            }
        }
        l.dirty[taskID] = struct{}{}
    }
    l.mu.Unlock()
    return st
}

// evictLocked drops TTL-expired entries, then enforces the cap by evicting
// the least-recently-seen task. Called with mu held from add.
func (l *TaskBudgetLedger) evictLocked(now time.Time) {
    if l.ttl > 0 && len(l.entries) > 0 {
        cutoff := now.Add(-l.ttl)
        for id, e := range l.entries {
            if e.lastSeen.Before(cutoff) {
                delete(l.entries, id)
            }
        }
    }
    if l.maxTasks > 0 && len(l.entries) >= l.maxTasks {
        oldestID := ""
        var oldest time.Time
        for id, e := range l.entries {
            if oldestID == "" || e.lastSeen.Before(oldest) {
                oldestID = id
                oldest = e.lastSeen
            }
        }
        if oldestID != "" {
            delete(l.entries, oldestID)
        }
    }
}

// flushDirty snapshots the dirty entries and hands them to the projection
// sink (single debounced timer; safe to race with Add).
func (l *TaskBudgetLedger) flushDirty() {
    l.mu.Lock()
    if len(l.dirty) == 0 || l.flush == nil {
        l.mu.Unlock()
        return
    }
    ids := make([]string, 0, len(l.dirty))
    for id := range l.dirty {
        ids = append(ids, id)
    }
    l.dirty = make(map[string]struct{})
    out := make([]TaskBudgetSpend, 0, len(ids))
    for _, id := range ids {
        e, ok := l.entries[id]
        if !ok {
            continue
        }
        state := "ok"
        if e.hardNotified {
            state = "hard"
        } else if e.softNotified {
            state = "warn"
        }
        out = append(out, TaskBudgetSpend{
            TaskID:       id,
            InputTokens:  e.inputTokens,
            OutputTokens: e.outputTokens,
            CostUSD:      e.costUSD,
            State:        state,
        })
    }
    flushFn := l.flush
    l.mu.Unlock()
    flushFn(out)
}

// Len reports the live task count (test/admin introspection).
func (l *TaskBudgetLedger) Len() int {
    l.mu.Lock()
    defer l.mu.Unlock()
    return len(l.entries)
}

// newTaskBudgetLedgerFromConfig builds the ledger from the startup snapshot.
// Bounds and cadence come from routing.task_budget (ttl/max_tasks/
// flush_interval_seconds); the enabled flag is read per-request so
// hot-reload can toggle the feature without recreating the ledger.
func newTaskBudgetLedgerFromConfig(cfg *config.ConfigSnapshot) *TaskBudgetLedger {
    tb := cfg.Config.Routing.TaskBudget
    ttl := time.Duration(tb.TTLSeconds) * time.Second
    if ttl <= 0 {
        ttl = time.Hour
    }
    flushEvery := time.Duration(tb.FlushIntervalSeconds) * time.Second
    if flushEvery <= 0 {
        flushEvery = 5 * time.Second
    }
    maxTasks := tb.MaxTasks
    if maxTasks <= 0 {
        maxTasks = 10000
    }
    return NewTaskBudgetLedger(ttl, maxTasks, flushEvery, func(spends []TaskBudgetSpend) {
        for _, sp := range spends {
            if sp.State == "ok" {
                continue
            }
            slog.Info("task budget flush", "task", sp.TaskID,
                "input_tokens", sp.InputTokens, "output_tokens", sp.OutputTokens,
                "cost_usd", sp.CostUSD, "state", sp.State)
        }
    })
}

// taskBudgetAdmit is the request-start gate: resolve trusted task
// attribution, evaluate the ledger, and apply the configured action.
// Returns false when the request is rejected (reject_402). routeReq may be
// mutated (ForceLocal downgrade, advisor hint suppressed at soft).
func (s *Server) taskBudgetAdmit(ctx context.Context, w http.ResponseWriter, routeReq *router.RouteRequest) bool {
    snap := config.SnapshotFromContext(ctx)
    if snap == nil || !snap.Config.Routing.TaskBudget.Enabled {
        return true
    }
    tb := snap.Config.Routing.TaskBudget
    keyName := "anonymous"
    isMaster := false
    if kc := middleware.GetAuthKeyConfig(ctx); kc != nil && kc.Name != "" {
        keyName = kc.Name
    }
    if p := middleware.PrincipalFromContext(ctx); p != nil && p.IsMaster {
        isMaster = true
    }
    tc := taskContextForSink(ctx, keyName, isMaster, snap.Config.Correlation.TrustedTaskKeys)
    if tc.WorkItemID == "" {
        return true
    }
    // #950: durable mode replaces the check-then-charge ledger with a
    // fsynced reservation (reserve before forwarding, settle after).
    if tb.Durable {
        return s.taskBudgetAdmitDurable(ctx, w, routeReq, tc, tb)
    }
    st := s.taskLedger.check(taskBudgetKey(tc), tb.MaxTokens, tb.MaxCostUSD, tb.SoftRatio)
    tenantHash := taskBudgetTenantHash(ctx)
    emitBudgetEvent := func(eventType string, state taskBudgetState) {
        if s.opsEmitter == nil {
            return
        }
        s.opsEmitter.Emit(ops.Event{
            Source:     "gateway",
            TenantHash: tenantHash,
            EventType:  eventType,
            Payload: map[string]any{
                "backend":        string(routeReq.Model),
                "ratio":          state.ratio,
                "hard_action":    tb.HardAction,
                "remain_tokens":  state.remainTokens,
                "remain_cost":    state.remainCost,
            },
        })
    }
    if st.hard {
        if st.hardEdge {
            emitBudgetEvent("task_budget_hard", st)
        }
        switch tb.HardAction {
        case "fallback_local":
            routeReq.ForceLocal = "task_budget_hard_fallback_local"
            slog.Info("task budget hard: downgrading to local",
                "task", tc.WorkItemID, "ratio", st.ratio)
            return true
        case "warn_only":
            slog.Warn("task budget hard exceeded (warn_only action)",
                "task", tc.WorkItemID, "ratio", st.ratio)
            return true
        default: // reject_402
            slog.Info("task budget hard: rejecting with 402",
                "task", tc.WorkItemID, "ratio", st.ratio)
            writeTaskBudget402(w, tb)
            return false
        }
    }
    if st.soft {
        w.Header().Set(budgetHeaderState, "warn")
        w.Header().Set(budgetHeaderRemaining, fmt.Sprintf(`{"tokens":%d,"cost_usd":%.6f}`, st.remainTokens, st.remainCost))
        // Raise the escalation bar: suppress advisor-tier auto-upgrade so a
        // near-budget task does not steer itself onto paid cloud.
        if routeReq.TierHint == router.TierHintAdvisor {
            routeReq.TierHint = router.TierHintLocalPreferred
        }
        if st.softEdge {
            emitBudgetEvent("task_budget_soft", st)
        }
        slog.Debug("task budget soft warn", "task", tc.WorkItemID, "ratio", st.ratio)
    }
    return true
}

// taskBudgetRecord accumulates one accounted call into the ledger (called
// from recordAndCharge after the billed cost is known). No-op when the
// feature is off or the call was unattributed. Durable mode (#950) settles
// the attempt's reservation with the actual usage instead.
func (s *Server) taskBudgetRecord(ctx context.Context, tc taskContext, promptTokens, completionTokens int, costUSD float64) {
    snap := config.SnapshotFromContext(ctx)
    if snap == nil || !snap.Config.Routing.TaskBudget.Enabled || tc.WorkItemID == "" {
        return
    }
    tb := snap.Config.Routing.TaskBudget
    if tb.Durable {
        s.taskBudgetSettleDurable(ctx, taskBudgetKey(tc), taskBudgetAttemptKey(ctx, tc), promptTokens, completionTokens, costUSD)
        return
    }
    if s.taskLedger == nil {
        return
    }
    workItemID := tc.WorkItemID
    st := s.taskLedger.add(taskBudgetKey(tc), int64(promptTokens), int64(completionTokens), costUSD, tb.MaxTokens, tb.MaxCostUSD, tb.SoftRatio)
    if st.hardEdge || st.softEdge {
        slog.Info("task budget threshold crossed post-response",
            "task", workItemID, "ratio", st.ratio, "hard", st.hard)
    }
}

func taskBudgetKey(tc taskContext) string {
    if !tc.versioned {
        return tc.WorkItemID
    }
    scope := fmt.Sprintf("%q/%q/%q", tc.OrganizationID, tc.TaskID, tc.WorkItemID)
    // Work-item headers cannot contain NUL. Reserve this namespace without
    // remapping existing legacy balances; JSONL escapes the separator.
    return fmt.Sprintf("\x00v1:%x", sha256.Sum256([]byte(scope)))
}

// taskBudgetTenantHash resolves the ops-event tenant hash (best-effort).
func taskBudgetTenantHash(ctx context.Context) string {
    if lease := middleware.IdentityLeaseFromContext(ctx); lease != nil && lease.TenantID != "" {
        return ops.TenantHash(lease.TenantID)
    }
    return ""
}

// writeTaskBudget402 emits the hard-cutoff denial: 402 with the #765
// insufficient_quota envelope semantics (error_code task_budget_exceeded).
func writeTaskBudget402(w http.ResponseWriter, tb config.TaskBudgetConfig) {
    w.Header().Set("Content-Type", "application/json")
    w.Header().Set(budgetHeaderState, "exhausted")
    w.WriteHeader(http.StatusPaymentRequired)
    fmt.Fprintf(w, `{"error":{"message":"Task budget exhausted (max_cost_usd=%g, max_tokens=%d)","type":"insufficient_quota","details":{"error_code":"task_budget_exceeded"}}}`, tb.MaxCostUSD, tb.MaxTokens)
}
