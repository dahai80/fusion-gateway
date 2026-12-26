package server

// #950: durable fail-closed task budget — reservation at admit (before
// forwarding), settlement replaces the reservation, restart replays the
// journal, incomplete attempts block settlement, journal loss fails closed.

import (
    "context"
    "net/http/httptest"
    "path/filepath"
    "strings"
    "testing"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/budgetjournal"
    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/middleware"
    "github.com/fusion-gateway/fusion-gateway/internal/router"
    "github.com/fusion-gateway/fusion-gateway/internal/tokenizer"
)

func durableBudgetServer(t *testing.T, hardAction string) (*Server, string) {
    t.Helper()
    dir := t.TempDir()
    path := filepath.Join(dir, "budget_journal.jsonl")
    s := newTestServerIdentity()
    s.cfg.Config.Routing.TaskBudget = config.TaskBudgetConfig{
        Enabled: true, MaxTokens: 1000, MaxCostUSD: 0,
        SoftRatio: 0.8, HardAction: hardAction,
        TTLSeconds: 3600, MaxTasks: 100, FlushIntervalSeconds: 5,
        Durable: true, JournalPath: path, JournalMaxBytes: 1 << 20,
        ReservationTokens: 100, ReservationTTLSeconds: 3600,
    }
    s.cfg.Config.Correlation.TrustedTaskKeys = []string{"worker"}
    s.taskLedger = NewTaskBudgetLedger(time.Hour, 100, 0, nil)
    j, err := budgetjournal.Open(path, 1<<20)
    if err != nil {
        t.Fatalf("open budget journal: %v", err)
    }
    s.budgetJournal = j
    t.Cleanup(func() { j.Close() })
    return s, path
}

// durableAdmitCtx builds a trusted ctx with task + attempt headers and a
// token budget of in+out predicted tokens.
func durableAdmitCtx(s *Server, workItem, attemptID string, inTokens int) context.Context {
    req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader("{}"))
    req = withTaskContext(req, taskContext{WorkItemID: workItem, AttemptID: attemptID})
    ctx := config.WithSnapshot(req.Context(), s.cfg)
    ctx = middleware.ContextWithPrincipal(ctx,
        &middleware.Principal{KeyConfig: &config.AuthKeyConfig{Name: "worker"}})
    return tokenizer.WithTokenBudget(ctx, tokenizer.TokenBudget{
        InputTokens: inTokens, PredictOutputTokens: 0, TotalBudget: inTokens,
    })
}

func Test950_DurableReserveAdmitsThenRejects402(t *testing.T) {
    s, _ := durableBudgetServer(t, "reject_402")
    routeReq := &router.RouteRequest{Model: "test-model"}
    // Budget 1000; each reservation = input(600) + max(predicted, reservation 100) = 600.
    if !s.taskBudgetAdmit(durableAdmitCtx(s, "task-d", "att-1", 600), httptest.NewRecorder(), routeReq) {
        t.Fatal("first admission must pass")
    }
    w := httptest.NewRecorder()
    if s.taskBudgetAdmit(durableAdmitCtx(s, "task-d", "att-2", 600), w, routeReq) {
        t.Fatal("second admission must be rejected: 600+600 > 1000")
    }
    if w.Code != 402 {
        t.Fatalf("status = %d, want 402", w.Code)
    }
    if !strings.Contains(w.Body.String(), "task_budget_exceeded") {
        t.Fatalf("body missing task_budget_exceeded: %s", w.Body.String())
    }
}

func Test950_DurableReserveIdempotentRetry(t *testing.T) {
    s, _ := durableBudgetServer(t, "reject_402")
    routeReq := &router.RouteRequest{Model: "test-model"}
    // Same attempt id retried: the reserve overwrites, never double-counts,
    // so both admissions pass.
    for i := 0; i < 2; i++ {
        w := httptest.NewRecorder()
        if !s.taskBudgetAdmit(durableAdmitCtx(s, "task-r", "att-retry", 600), w, routeReq) {
            t.Fatalf("retry admission %d rejected: %d %s", i, w.Code, w.Body.String())
        }
    }
    e, _ := s.budgetJournal.Entry("task-r")
    if len(e.Reservations) != 1 {
        t.Fatalf("reservations = %d, want 1", len(e.Reservations))
    }
}

func Test950_DurableSettleReplacesReservation(t *testing.T) {
    s, _ := durableBudgetServer(t, "reject_402")
    routeReq := &router.RouteRequest{Model: "test-model"}
    ctx := durableAdmitCtx(s, "task-s", "att-1", 600)
    if !s.taskBudgetAdmit(ctx, httptest.NewRecorder(), routeReq) {
        t.Fatal("admission must pass")
    }
    s.taskBudgetRecord(ctx, taskContext{WorkItemID: "task-s", AttemptID: "att-1"}, 300, 100, 0.01)
    e, _ := s.budgetJournal.Entry("task-s")
    if e.SettledTokens != 400 {
        t.Fatalf("settled = %d, want 400", e.SettledTokens)
    }
    if len(e.Reservations) != 0 {
        t.Fatalf("reservation must be consumed, got %d", len(e.Reservations))
    }
    // 400 of 1000 used: a fresh 400 reservation (300 input + 100 reserve)
    // still fits.
    if !s.taskBudgetAdmit(durableAdmitCtx(s, "task-s", "att-2", 300), httptest.NewRecorder(), routeReq) {
        t.Fatal("admission after settle must reflect real usage, not stale reservation")
    }
}

func Test950_DurableIncompleteAttemptBlocksSettlement(t *testing.T) {
    s, _ := durableBudgetServer(t, "reject_402")
    routeReq := &router.RouteRequest{Model: "test-model"}
    ctx := durableAdmitCtx(s, "task-i", "att-1", 600)
    if !s.taskBudgetAdmit(ctx, httptest.NewRecorder(), routeReq) {
        t.Fatal("admission must pass")
    }
    ctx = context.WithValue(ctx, attemptJournalIncompleteKey{}, true)
    s.taskBudgetRecord(ctx, taskContext{WorkItemID: "task-i", AttemptID: "att-1"}, 0, 0, 0)
    e, _ := s.budgetJournal.Entry("task-i")
    if len(e.Reservations) != 1 {
        t.Fatal("incomplete attempt must keep its reservation (settlement blocked)")
    }
    // The held reservation still counts: the next attempt cannot fit.
    if s.taskBudgetAdmit(durableAdmitCtx(s, "task-i", "att-2", 600), httptest.NewRecorder(), routeReq) {
        t.Fatal("held reservation must block the next admission (fail-closed)")
    }
}

func Test950_DurableReservationTTLRelease(t *testing.T) {
    s, _ := durableBudgetServer(t, "reject_402")
    s.cfg.Config.Routing.TaskBudget.ReservationTTLSeconds = 1
    routeReq := &router.RouteRequest{Model: "test-model"}
    if !s.taskBudgetAdmit(durableAdmitCtx(s, "task-t", "att-1", 600), httptest.NewRecorder(), routeReq) {
        t.Fatal("first admission must pass")
    }
    time.Sleep(1100 * time.Millisecond)
    if !s.taskBudgetAdmit(durableAdmitCtx(s, "task-t", "att-2", 600), httptest.NewRecorder(), routeReq) {
        t.Fatal("expired reservation must be released, freeing budget")
    }
}

func Test950_DurableRestartReplay(t *testing.T) {
    s, path := durableBudgetServer(t, "reject_402")
    routeReq := &router.RouteRequest{Model: "test-model"}
    ctx := durableAdmitCtx(s, "task-x", "att-1", 600)
    if !s.taskBudgetAdmit(ctx, httptest.NewRecorder(), routeReq) {
        t.Fatal("admission must pass")
    }
    s.taskBudgetRecord(ctx, taskContext{WorkItemID: "task-x", AttemptID: "att-1"}, 400, 100, 0.01)
    if err := s.budgetJournal.Close(); err != nil {
        t.Fatalf("close: %v", err)
    }
    s.budgetJournal = nil

    // Restart: a fresh server over the same journal path.
    s2 := newTestServerIdentity()
    s2.cfg.Config.Routing.TaskBudget = s.cfg.Config.Routing.TaskBudget
    s2.cfg.Config.Correlation.TrustedTaskKeys = []string{"worker"}
    s2.taskLedger = NewTaskBudgetLedger(time.Hour, 100, 0, nil)
    j, err := budgetjournal.Open(path, 1<<20)
    if err != nil {
        t.Fatalf("reopen: %v", err)
    }
    s2.budgetJournal = j
    t.Cleanup(func() { j.Close() })

    // 500 settled of 1000: a 600 reservation must not fit.
    if s2.taskBudgetAdmit(durableAdmitCtx(s2, "task-x", "att-2", 600), httptest.NewRecorder(), routeReq) {
        t.Fatal("restarted server must honor settled spend from the journal")
    }
    if !s2.taskBudgetAdmit(durableAdmitCtx(s2, "task-x", "att-3", 300), httptest.NewRecorder(), routeReq) {
        t.Fatal("restarted server must admit within the remaining budget")
    }
}

func Test950_DurableJournalUnavailableFailsClosed(t *testing.T) {
    s, _ := durableBudgetServer(t, "reject_402")
    if err := s.budgetJournal.Close(); err != nil {
        t.Fatalf("close: %v", err)
    }
    s.budgetJournal = nil
    w := httptest.NewRecorder()
    if s.taskBudgetAdmit(durableAdmitCtx(s, "task-u", "att-1", 600), w, &router.RouteRequest{Model: "m"}) {
        t.Fatal("durable mode without a journal must fail closed")
    }
    if w.Code != 503 {
        t.Fatalf("status = %d, want 503", w.Code)
    }
    if !strings.Contains(w.Body.String(), "budget_journal_unavailable") {
        t.Fatalf("body missing budget_journal_unavailable: %s", w.Body.String())
    }
}

func Test950_DurableFallbackLocalKeepsReservation(t *testing.T) {
    s, _ := durableBudgetServer(t, "fallback_local")
    routeReq := &router.RouteRequest{Model: "test-model"}
    // First fill: settle 950 of 1000.
    ctx := durableAdmitCtx(s, "task-f", "att-0", 600)
    if !s.taskBudgetAdmit(ctx, httptest.NewRecorder(), routeReq) {
        t.Fatal("first admission must pass")
    }
    s.taskBudgetRecord(ctx, taskContext{WorkItemID: "task-f", AttemptID: "att-0"}, 850, 100, 0)
    // A reservation crossing the ceiling must downgrade to local, not 402.
    if !s.taskBudgetAdmit(durableAdmitCtx(s, "task-f", "att-1", 600), httptest.NewRecorder(), routeReq) {
        t.Fatal("fallback_local must not reject")
    }
    if routeReq.ForceLocal == "" {
        t.Fatal("fallback_local must set ForceLocal on the route request")
    }
}
