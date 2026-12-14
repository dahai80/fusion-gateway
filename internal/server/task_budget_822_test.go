package server

// #822: task budget ledger tests — accumulation across requests, soft
// header at the configured ratio, hard action per mode, TTL/cap eviction,
// and the untrusted-task no-op rule.

import (
    "context"
    "net/http/httptest"
    "strings"
    "testing"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/middleware"
    "github.com/fusion-gateway/fusion-gateway/internal/router"
)

func budgetLedger(t *testing.T, maxTokens int64, maxCost, softRatio float64) *TaskBudgetLedger {
    t.Helper()
    return NewTaskBudgetLedger(time.Hour, 0, 0, nil)
}

func Test822_AccumulationAcrossRequests(t *testing.T) {
    l := budgetLedger(t, 1000, 0, 0.8)
    st := l.add("task-a", 300, 200, 0.0, 1000, 0, 0.8)
    if st.soft || st.hard {
        t.Fatalf("first add must stay below soft, got %+v", st)
    }
    st = l.add("task-a", 300, 100, 0.0, 1000, 0, 0.8)
    if !st.soft || st.hard {
        t.Fatalf("900/1000 tokens must be soft-warn, got %+v", st)
    }
    if st.remainTokens != 100 {
        t.Fatalf("remaining tokens = 100 expected, got %d", st.remainTokens)
    }
    st = l.add("task-a", 100, 50, 0.0, 1000, 0, 0.8)
    if !st.hard {
        t.Fatalf("1050/1000 tokens must be hard, got %+v", st)
    }
}

func Test822_SoftEdgeFiresOnce(t *testing.T) {
    l := budgetLedger(t, 1000, 0, 0.8)
    st := l.add("task-e", 450, 400, 0.0, 1000, 0, 0.8)
    if !st.softEdge {
        t.Fatalf("first crossing must set softEdge, got %+v", st)
    }
    st = l.add("task-e", 10, 10, 0.0, 1000, 0, 0.8)
    if st.softEdge {
        t.Fatalf("softEdge must fire once per crossing, got %+v", st)
    }
}

func Test822_CostCeilingDrivesRatio(t *testing.T) {
    l := budgetLedger(t, 0, 1.0, 0.8)
    st := l.add("task-c", 0, 0, 0.85, 0, 1.0, 0.8)
    if !st.soft || st.hard {
        t.Fatalf("85%% of cost ceiling must be soft, got %+v", st)
    }
    st = l.add("task-c", 0, 0, 0.20, 0, 1.0, 0.8)
    if !st.hard {
        t.Fatalf("105%% of cost ceiling must be hard, got %+v", st)
    }
}

func Test822_CapEvictsOldest(t *testing.T) {
    l := NewTaskBudgetLedger(0, 2, 0, nil)
    base := time.Now()
    l.now = func() time.Time { return base }
    l.add("old", 1, 1, 0, 0, 0, 0.8)
    l.now = func() time.Time { return base.Add(time.Second) }
    l.add("new", 1, 1, 0, 0, 0, 0.8)
    l.now = func() time.Time { return base.Add(2 * time.Second) }
    l.add("newest", 1, 1, 0, 0, 0, 0.8)
    if got := l.Len(); got != 2 {
        t.Fatalf("cap 2 must keep 2 entries, got %d", got)
    }
    l.mu.Lock()
    _, oldThere := l.entries["old"]
    _, newThere := l.entries["new"]
    l.mu.Unlock()
    if oldThere {
        t.Fatal("oldest task must be evicted at cap")
    }
    if !newThere {
        t.Fatal("recent task must survive cap eviction")
    }
}

func Test822_TTLEvictsIdle(t *testing.T) {
    l := NewTaskBudgetLedger(time.Minute, 0, 0, nil)
    base := time.Now()
    l.now = func() time.Time { return base }
    l.add("idle", 1, 1, 0, 0, 0, 0.8)
    l.now = func() time.Time { return base.Add(2 * time.Minute) }
    l.add("fresh", 1, 1, 0, 0, 0, 0.8)
    l.mu.Lock()
    _, idleThere := l.entries["idle"]
    l.mu.Unlock()
    if idleThere {
        t.Fatal("idle task must be TTL-evicted on next add")
    }
}

// budgetAdmitCtx builds a trusted-caller ctx carrying task headers.
func budgetAdmitCtx(s *Server, workItem string, trusted bool) context.Context {
    req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader("{}"))
    req = withTaskContext(req, taskContext{WorkItemID: workItem})
    ctx := config.WithSnapshot(req.Context(), s.cfg)
    if trusted {
        ctx = middleware.ContextWithPrincipal(ctx,
            &middleware.Principal{KeyConfig: &config.AuthKeyConfig{Name: "worker"}})
    }
    return ctx
}

func budgetServer(t *testing.T, hardAction string) *Server {
    t.Helper()
    s := newTestServerIdentity()
    s.cfg.Config.Routing.TaskBudget = config.TaskBudgetConfig{
        Enabled: true, MaxTokens: 1000, MaxCostUSD: 0,
        SoftRatio: 0.8, HardAction: hardAction,
        TTLSeconds: 3600, MaxTasks: 100, FlushIntervalSeconds: 5,
    }
    s.cfg.Config.Correlation.TrustedTaskKeys = []string{"worker"}
    s.taskLedger = NewTaskBudgetLedger(time.Hour, 100, 0, nil)
    return s
}

func Test822_UntrustedTaskIsNoOp(t *testing.T) {
    s := budgetServer(t, "reject_402")
    w := httptest.NewRecorder()
    routeReq := &router.RouteRequest{Model: "glm-cloud/glm-5"}
    if !s.taskBudgetAdmit(budgetAdmitCtx(s, "task-x", false), w, routeReq) {
        t.Fatal("untrusted task must never reject")
    }
    if w.Header().Get(budgetHeaderState) != "" {
        t.Fatalf("untrusted task must not stamp budget headers, got %q", w.Header().Get(budgetHeaderState))
    }
    if s.taskLedger.Len() != 0 {
        t.Fatalf("untrusted task must not enter the ledger, got %d", s.taskLedger.Len())
    }
}

func Test822_HardReject402(t *testing.T) {
    s := budgetServer(t, "reject_402")
    s.taskLedger.add("task-h", 1000, 500, 0, 1000, 0, 0.8)
    w := httptest.NewRecorder()
    routeReq := &router.RouteRequest{Model: "glm-cloud/glm-5"}
    if s.taskBudgetAdmit(budgetAdmitCtx(s, "task-h", true), w, routeReq) {
        t.Fatal("hard budget with reject_402 must deny the request")
    }
    if w.Code != 402 {
        t.Fatalf("expected 402, got %d", w.Code)
    }
    if !strings.Contains(w.Body.String(), "task_budget_exceeded") {
        t.Fatalf("402 body must carry task_budget_exceeded, got %s", w.Body.String())
    }
    if w.Header().Get(budgetHeaderState) != "exhausted" {
        t.Fatalf("402 must stamp exhausted state, got %q", w.Header().Get(budgetHeaderState))
    }
}

func Test822_HardFallbackLocal(t *testing.T) {
    s := budgetServer(t, "fallback_local")
    s.taskLedger.add("task-f", 1000, 500, 0, 1000, 0, 0.8)
    w := httptest.NewRecorder()
    routeReq := &router.RouteRequest{Model: "glm-cloud/glm-5"}
    if !s.taskBudgetAdmit(budgetAdmitCtx(s, "task-f", true), w, routeReq) {
        t.Fatal("fallback_local must not reject")
    }
    if routeReq.ForceLocal != "task_budget_hard_fallback_local" {
        t.Fatalf("fallback_local must pin local via ForceLocal, got %q", routeReq.ForceLocal)
    }
}

func Test822_HardWarnOnly(t *testing.T) {
    s := budgetServer(t, "warn_only")
    s.taskLedger.add("task-w", 1000, 500, 0, 1000, 0, 0.8)
    w := httptest.NewRecorder()
    routeReq := &router.RouteRequest{Model: "glm-cloud/glm-5"}
    if !s.taskBudgetAdmit(budgetAdmitCtx(s, "task-w", true), w, routeReq) {
        t.Fatal("warn_only must not reject")
    }
    if routeReq.ForceLocal != "" {
        t.Fatalf("warn_only must not pin local, got %q", routeReq.ForceLocal)
    }
}

func Test822_SoftHeaderSuppressesAdvisor(t *testing.T) {
    s := budgetServer(t, "reject_402")
    s.taskLedger.add("task-s", 450, 400, 0, 1000, 0, 0.8)
    w := httptest.NewRecorder()
    routeReq := &router.RouteRequest{Model: "glm-cloud/glm-5", TierHint: router.TierHintAdvisor}
    if !s.taskBudgetAdmit(budgetAdmitCtx(s, "task-s", true), w, routeReq) {
        t.Fatal("soft budget must not reject")
    }
    if w.Header().Get(budgetHeaderState) != "warn" {
        t.Fatalf("soft budget must stamp warn, got %q", w.Header().Get(budgetHeaderState))
    }
    if routeReq.TierHint != router.TierHintLocalPreferred {
        t.Fatalf("advisor hint must be suppressed at soft, got %q", routeReq.TierHint)
    }
}

func Test822_DisabledIsNoOp(t *testing.T) {
    s := budgetServer(t, "reject_402")
    s.cfg.Config.Routing.TaskBudget.Enabled = false
    w := httptest.NewRecorder()
    routeReq := &router.RouteRequest{Model: "glm-cloud/glm-5"}
    if !s.taskBudgetAdmit(budgetAdmitCtx(s, "task-d", true), w, routeReq) {
        t.Fatal("disabled feature must never reject")
    }
    if w.Header().Get(budgetHeaderState) != "" {
        t.Fatal("disabled feature must not stamp headers")
    }
}
