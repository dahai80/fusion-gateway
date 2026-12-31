package server

// Task budget durable enforcement (#950): reservation-based fail-closed
// admission on top of the #822 ledger. Each admitted attempt fsyncs a
// reserve record BEFORE the request is forwarded, so concurrent attempts
// cannot all pass the check before any charge lands (exactly-one-admitted);
// settlement (#844 recordAndCharge) replaces the reservation with actual
// usage. Settled spend and open reservations survive restarts via journal
// replay. An incomplete upstream attempt keeps its reservation held
// (settlement blocked until reconciliation) — over-count, never under-count.

import (
    "context"
    "fmt"
    "log/slog"
    "net/http"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/budgetjournal"
    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/middleware"
    "github.com/fusion-gateway/fusion-gateway/internal/router"
    "github.com/fusion-gateway/fusion-gateway/internal/tokenizer"
)

// defaultBudgetJournalMaxBytes mirrors the attempt journal's compaction
// bound; the budget journal is smaller (one record per reserve/settle).
const defaultBudgetJournalMaxBytes = 16 << 20

const defaultTaskReservationTokens = 4096
const defaultTaskReservationTTLSeconds = 3600

// initBudgetJournal opens the durable budget journal when routing.task_budget
// is enabled in durable mode. nil = disabled or open failed (durable admission
// then fails closed per request; the in-memory #822 ledger keeps running).
// Startup-only, like accounting.attempt_journal — a hot-reload flip of
// `durable` logs an ERROR and does not open a journal mid-run.
func initBudgetJournal(cfg *config.ConfigSnapshot) *budgetjournal.Journal {
    if !cfg.Config.Routing.TaskBudget.Enabled || !cfg.Config.Routing.TaskBudget.Durable {
        return nil
    }
    j, err := openBudgetJournal(cfg)
    if err != nil {
        slog.Error("task budget journal open failed; durable enforcement will fail closed until restart with a usable journal",
            "error", err)
        return nil
    }
    return j
}

// openBudgetJournal builds the durable budget journal from the startup
// snapshot. Empty path resolves under store.data_dir like the attempt
// journal. Nil return = open failed (caller keeps durable enforcement
// fail-closed: admission rejects until the journal is available).
func openBudgetJournal(cfg *config.ConfigSnapshot) (*budgetjournal.Journal, error) {
    tb := cfg.Config.Routing.TaskBudget
    path := tb.JournalPath
    if path == "" {
        path = filepathJoinBudget(cfg.Config.Store.DataDir)
    }
    maxBytes := tb.JournalMaxBytes
    if maxBytes <= 0 {
        maxBytes = defaultBudgetJournalMaxBytes
    }
    j, err := budgetjournal.Open(path, maxBytes)
    if err != nil {
        return nil, err
    }
    tasks := j.Tasks()
    slog.Info("task budget journal wired (#950)", "path", path, "max_bytes", maxBytes, "tasks_replayed", tasks)
    return j, nil
}

func filepathJoinBudget(dataDir string) string {
    if dataDir == "" {
        dataDir = "data"
    }
    return dataDir + "/budget_journal.jsonl"
}

// taskBudgetAttemptKey is the stable idempotency key for one attempt: the
// client's X-Fusion-Attempt-Id when present, else the gateway request log
// id (unique per request). Callers that retry without an attempt id get a
// fresh key (logged) — retries that must not double-count need the header.
func taskBudgetAttemptKey(ctx context.Context, tc taskContext) string {
    if tc.reservationID != "" {
        return tc.reservationID
    }
    if tc.AttemptID != "" {
        return tc.AttemptID
    }
    if entry := middleware.GetRequestLog(ctx); entry != nil && entry.ID != "" {
        return entry.ID
    }
    return ""
}

// taskBudgetReserveTokens sizes the reservation: measured/predicted input
// plus the larger of the predicted output and the configured completion
// reserve.
func taskBudgetReserveTokens(tb config.TaskBudgetConfig, budget tokenizer.TokenBudget, hasBudget bool) int64 {
    reserve := tb.ReservationTokens
    if reserve <= 0 {
        reserve = defaultTaskReservationTokens
    }
    if !hasBudget {
        return reserve
    }
    out := int64(budget.PredictOutputTokens)
    if out < reserve {
        out = reserve
    }
    return int64(budget.InputTokens) + out
}

// taskBudgetDurableRatio computes the post-reservation ratio against the
// active ceilings (settled + open reservations + this attempt's estimate).
func taskBudgetDurableRatio(entry budgetjournal.Entry, addTokens, addCost, maxTokens, maxCost float64, maxTokensInt int64) float64 {
    ratio := 0.0
    if maxTokensInt > 0 {
        total := float64(entry.SettledTokens+entry.ReservedTokens()) + addTokens
        ratio = total / float64(maxTokensInt)
    }
    if maxCost > 0 {
        costTotal := entry.SettledCost + reservedCost(entry) + addCost
        if r := costTotal / maxCost; r > ratio {
            ratio = r
        }
    }
    return ratio
}

func reservedCost(entry budgetjournal.Entry) float64 {
    var c float64
    for _, r := range entry.Reservations {
        c += r.CostUSD
    }
    return c
}

// taskBudgetSweepExpiredReleases releases reservations older than the TTL
// (crashed in-flight attempts). Lazy sweep on the task's next admission;
// every release is logged as a reconciliation event.
func (s *Server) taskBudgetSweepExpired(taskID string, tb config.TaskBudgetConfig, now time.Time) {
    ttl := time.Duration(tb.ReservationTTLSeconds) * time.Second
    if ttl <= 0 {
        ttl = time.Duration(defaultTaskReservationTTLSeconds) * time.Second
    }
    entry, ok := s.budgetJournal.Entry(taskID)
    if !ok {
        return
    }
    for attemptID, r := range entry.Reservations {
        if now.Sub(r.At) <= ttl {
            continue
        }
        if err := s.budgetJournal.Append(budgetjournal.Record{
            TaskID: taskID, AttemptID: attemptID, Kind: budgetjournal.KindRelease,
            Timestamp: now,
        }); err != nil {
            slog.Warn("task budget: reservation release append failed", "error", err, "task", taskID)
            return
        }
        slog.Warn("task budget: expired reservation released (reconciliation)",
            "task", taskID, "attempt", attemptID, "tokens", r.Tokens,
            "age_seconds", int(now.Sub(r.At).Seconds()))
    }
}

// taskBudgetAdmitDurable is the #950 admission path: reserve first, evaluate
// after (the fsynced reserve itself is the concurrency barrier), release on
// rejection. Returns false when the request must not be forwarded.
func (s *Server) taskBudgetAdmitDurable(ctx context.Context, w http.ResponseWriter, routeReq *router.RouteRequest, tc taskContext, tb config.TaskBudgetConfig) bool {
    if s.budgetJournal == nil {
        // Durable mode without a usable journal = cannot account = fail closed.
        slog.Error("task budget durable mode active but journal unavailable; rejecting",
            "task", tc.WorkItemID)
        writeTaskBudgetJournalUnavailable(w)
        return false
    }
    taskID := taskBudgetKey(tc)
    s.taskBudgetSweepExpired(taskID, tb, time.Now())
    budget, hasBudget := tokenizer.BudgetFromContext(ctx)
    attemptKey := taskBudgetAttemptKey(ctx, tc)
    if attemptKey == "" {
        // No stable attempt key: still reserve (never forward unaccounted),
        // keyed on the work item so the reservation is visible and TTL-swept.
        attemptKey = "unkeyed"
        slog.Debug("task budget: no attempt id on trusted task request; reserving under unkeyed",
            "task", tc.WorkItemID)
    }
    reserveTokens := taskBudgetReserveTokens(tb, budget, hasBudget)
    reserveCost := float64(reserveTokens) / 1000 * tb.ReservationCostPer1KUSD
    if err := s.budgetJournal.Append(budgetjournal.Record{
        TaskID: taskID, AttemptID: attemptKey, Kind: budgetjournal.KindReserve,
        Tokens: reserveTokens, CostUSD: reserveCost,
    }); err != nil {
        slog.Error("task budget: reserve append failed; failing closed", "error", err, "task", tc.WorkItemID)
        writeTaskBudgetJournalUnavailable(w)
        return false
    }
    entry, _ := s.budgetJournal.Entry(taskID)
    ratio := taskBudgetDurableRatio(entry, 0, 0, float64(tb.MaxCostUSD), tb.MaxCostUSD, tb.MaxTokens)
    if ratio >= 1.0 {
        switch tb.HardAction {
        case "fallback_local":
            routeReq.ForceLocal = "task_budget_hard_fallback_local"
            slog.Info("task budget hard: downgrading to local",
                "task", tc.WorkItemID, "ratio", ratio)
            return true
        case "warn_only":
            slog.Warn("task budget hard exceeded (warn_only action)",
                "task", tc.WorkItemID, "ratio", ratio)
            return true
        default: // reject_402: release the just-made reservation, then 402.
            if err := s.budgetJournal.Append(budgetjournal.Record{
                TaskID: taskID, AttemptID: attemptKey, Kind: budgetjournal.KindRelease,
            }); err != nil {
                slog.Warn("task budget: reject release append failed; reservation held until TTL",
                    "error", err, "task", tc.WorkItemID)
            }
            slog.Info("task budget hard: rejecting with 402",
                "task", tc.WorkItemID, "ratio", ratio)
            writeTaskBudget402(w, tb)
            return false
        }
    }
    if ratio >= tb.SoftRatio {
        w.Header().Set(budgetHeaderState, "warn")
        remain := int64(float64(tb.MaxTokens)) - (entry.SettledTokens + entry.ReservedTokens())
        if remain < 0 {
            remain = 0
        }
        w.Header().Set(budgetHeaderRemaining, fmt.Sprintf(`{"tokens":%d,"cost_usd":%.6f}`, remain, entry.SettledCost))
        if routeReq.TierHint == router.TierHintAdvisor {
            routeReq.TierHint = router.TierHintLocalPreferred
        }
        slog.Debug("task budget soft warn (durable)", "task", tc.WorkItemID, "ratio", ratio)
    }
    return true
}

func (s *Server) releaseTaskBudgetReservation(ctx context.Context, tc taskContext) {
    snap := config.SnapshotFromContext(ctx)
    if tc.reservationID == "" || s.budgetJournal == nil || snap == nil || !snap.Config.Routing.TaskBudget.Durable {
        return
    }
    taskID := taskBudgetKey(tc)
    entry, ok := s.budgetJournal.Entry(taskID)
    if !ok {
        return
    }
    if _, reserved := entry.Reservations[tc.reservationID]; !reserved {
        return
    }
    if err := s.budgetJournal.Append(budgetjournal.Record{
        TaskID: taskID, AttemptID: tc.reservationID, Kind: budgetjournal.KindRelease,
    }); err != nil {
        slog.Warn("task budget replay reservation release failed", "error", err)
    }
}

// taskBudgetSettleDurable replaces the attempt's reservation with actual
// usage. Incomplete attempts keep their reservation (settlement blocked).
func (s *Server) taskBudgetSettleDurable(ctx context.Context, workItemID, attemptKey string, promptTokens, completionTokens int, costUSD float64) {
    if s.budgetJournal == nil || workItemID == "" {
        return
    }
    if attemptJournalIncomplete(ctx) {
        slog.Warn("task budget: incomplete attempt; reservation held pending reconciliation",
            "task", workItemID, "attempt", attemptKey)
        return
    }
    if attemptKey == "" {
        attemptKey = "unkeyed"
    }
    if err := s.budgetJournal.Append(budgetjournal.Record{
        TaskID: workItemID, AttemptID: attemptKey, Kind: budgetjournal.KindSettle,
        Tokens: int64(promptTokens + completionTokens), CostUSD: costUSD,
    }); err != nil {
        slog.Warn("task budget: settle append failed; reservation held until TTL",
            "error", err, "task", workItemID, "attempt", attemptKey)
    }
}

// writeTaskBudgetJournalUnavailable is the #950 fail-closed denial when the
// durable journal cannot accept writes: 503 with a distinct error code (the
// caller must know enforcement — not the budget — is what failed).
func writeTaskBudgetJournalUnavailable(w http.ResponseWriter) {
    w.Header().Set("Content-Type", "application/json")
    w.WriteHeader(http.StatusServiceUnavailable)
    fmt.Fprintf(w, `{"error":{"message":"Task budget journal unavailable; request not admitted (fail-closed)","type":"server_error","details":{"error_code":"budget_journal_unavailable"}}}`)
}
