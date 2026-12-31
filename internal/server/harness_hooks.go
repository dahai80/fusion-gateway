package server

import (
    "context"
    "crypto/sha256"
    "encoding/json"
    "errors"
    "fmt"
    "log/slog"
    "net/http"
    "strconv"
    "strings"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/adapter"
    "github.com/fusion-gateway/fusion-gateway/internal/harness"
    "github.com/fusion-gateway/fusion-gateway/internal/middleware"
    "github.com/fusion-gateway/fusion-gateway/internal/taskidentity"
    "github.com/fusion-gateway/fusion-gateway/internal/tokenizer"
)

type harnessStartContextKey struct{}

func harnessWithStart(ctx context.Context, start time.Time) context.Context {
    return context.WithValue(ctx, harnessStartContextKey{}, start)
}

func harnessIdentity(ctx context.Context) (string, string, bool) {
    keyName := "anonymous"
    teamID := ""
    isMaster := false
    if keyCfg := middleware.GetAuthKeyConfig(ctx); keyCfg != nil && keyCfg.Name != "" {
        keyName = keyCfg.Name
    }
    if principal := middleware.PrincipalFromContext(ctx); principal != nil {
        isMaster = principal.IsMaster
        if principal.Team != nil {
            teamID = principal.Team.ID
        }
    }
    if task := taskContextFromCtx(ctx); task.accepted && task.versioned {
        teamID = task.OrganizationID
    }
    if teamID == "" {
        teamID = keyName
    }
    return keyName, teamID, isMaster
}

func (s *Server) trustedHarnessTask(ctx context.Context) taskContext {
    keyName, _, isMaster := harnessIdentity(ctx)
    trustedKeys := []string(nil)
    if snap := s.snapshot(); snap != nil {
        trustedKeys = snap.Config.Correlation.TrustedTaskKeys
    }
    return taskContextForSink(ctx, keyName, isMaster, trustedKeys)
}

func (s *Server) preLLMHarness(ctx context.Context, w http.ResponseWriter, r *http.Request, req *adapter.ChatRequest, budget tokenizer.TokenBudget) bool {
    if s.harness == nil {
        return true
    }
    _, tenantID, _ := harnessIdentity(ctx)
    task := s.trustedHarnessTask(ctx)
    messages := make([]harness.Message, 0, len(req.Messages))
    for _, message := range req.Messages {
        messages = append(messages, harness.Message{Role: message.Role, Content: message.Content, ToolCalls: message.ToolCalls, ToolCallID: message.ToolCallID})
    }
    requestID, traceID := "", ""
    if entry := middleware.GetRequestLog(ctx); entry != nil {
        requestID, traceID = entry.RequestID, entry.TraceID
    }
    highRisk := task.WorkItemID != "" && strings.EqualFold(r.Header.Get("X-Fusion-Risk"), "high")
    if parsed, err := strconv.ParseBool(r.Header.Get("X-Fusion-High-Risk")); err == nil {
        highRisk = highRisk || (task.WorkItemID != "" && parsed)
    }
    graphID, sessionID := task.harnessScope()
    decision, err := s.harness.PreLLM(ctx, harness.PreLLMRequest{
        RequestID: requestID, LocalReservationID: task.reservationID, TenantID: tenantID, TraceID: traceID, Model: req.Model,
        NodeLabel: "gateway", GraphID: graphID, SessionID: sessionID, TaskIdentity: task.harnessIdentity(),
        Role: r.Header.Get("X-Fusion-Role"), PlanMode: r.Header.Get("X-Fusion-Plan-Mode"),
        BudgetTokens: int64(budget.TotalBudget), RawTokens: int64(budget.InputTokens),
        Messages: messages, HighRisk: highRisk,
    })
    if err != nil {
        var denied *harness.BudgetDeniedError
        if errors.As(err, &denied) {
            w.Header().Set("Content-Type", "application/json")
            w.WriteHeader(http.StatusTooManyRequests)
            _, _ = fmt.Fprintf(w, `{"error":{"message":%q,"type":"insufficient_quota","details":{"error_code":"L3_GLOBAL_BUDGET_EXHAUSTED","spent_tokens":%d,"limit_tokens":%d}}}`, denied.Error(), denied.SpentTokens, denied.LimitTokens)
            return false
        }
        if errors.Is(err, harness.ErrFailClosed) {
            w.Header().Set("Content-Type", "application/json")
            w.WriteHeader(http.StatusServiceUnavailable)
            _, _ = fmt.Fprintf(w, `{"error":{"message":%q,"type":"harness_unavailable","details":{"error_code":"HARNESS_PRE_LLM_UNAVAILABLE"}}}`, err.Error())
            return false
        }
        slog.Warn("harness pre_llm request failed", "error", err)
        return false
    }
    if len(decision.Messages) > 0 {
        compacted := make([]adapter.ChatMessage, 0, len(decision.Messages))
        for _, message := range decision.Messages {
            compacted = append(compacted, adapter.ChatMessage{Role: message.Role, Content: message.Content, ToolCalls: message.ToolCalls, ToolCallID: message.ToolCallID})
        }
        req.Messages = compacted
        slog.Info("harness pre_llm compacted messages", "model", req.Model, "messages", len(compacted))
    }
    return true
}

func (s *Server) emitHarnessPost(ctx context.Context, provider, model string, promptTokens, completionTokens int, abort bool, errorClass string) {
    if s.trustedHarnessTask(ctx).IdempotencyKey != "" {
        // There is no accepted usage settlement on this terminal path.
        s.releaseHarnessReservation(ctx)
        return
    }
    s.publishHarnessSettlement(ctx, provider, model, promptTokens, completionTokens, abort, errorClass)
}

func (s *Server) publishHarnessSettlement(ctx context.Context, provider, model string, promptTokens, completionTokens int, abort bool, errorClass string) {
    if s.harness == nil {
        return
    }
    cachedTokens := 0
    requestID := ""
    if entry := middleware.GetRequestLog(ctx); entry != nil {
        cachedTokens = entry.CachedTokens
        requestID = entry.RequestID
        if entry.ChannelName != "" {
            provider = entry.ChannelName
        }
    }
    start := time.Time{}
    if value, ok := ctx.Value(harnessStartContextKey{}).(time.Time); ok {
        start = value
    }
    durationMS := int64(0)
    if !start.IsZero() {
        durationMS = max(time.Since(start).Milliseconds(), 0)
    }
    task := s.trustedHarnessTask(ctx)
    _, tenantID, _ := harnessIdentity(ctx)
    const v1Prefix = "gw-task-v1:"
    const legacyEscapePrefix = "gw-legacy:"
    deliveryID := requestID
    if task.accepted && task.versioned {
        // The legacy receiver deduplicates on request_id alone. Translate only
        // the post_llm delivery key, never the public request ID or local usage.
        scope, _ := json.Marshal([4]string{task.OrganizationID, task.TaskID, task.WorkItemID, task.IdempotencyKey})
        deliveryID = fmt.Sprintf("%s%x", v1Prefix, sha256.Sum256(scope))
    } else if strings.HasPrefix(requestID, v1Prefix) || strings.HasPrefix(requestID, legacyEscapePrefix) {
        deliveryID = legacyEscapePrefix + requestID
    }
    event := harness.PostLLMEvent{
        RequestID: deliveryID, Provider: provider, Model: model,
        MeteredTokens: int64(max(promptTokens-cachedTokens, 0) + completionTokens),
        RawTokens: int64(promptTokens + completionTokens), CachedTokens: int64(cachedTokens),
        // #902 (RFC-012): explicit split + tenant for the Harness ledger.
        PromptTokens: int64(max(promptTokens-cachedTokens, 0)), CompletionTokens: int64(completionTokens),
        TenantID: tenantID,
        GenerationDurationMS: durationMS, Abort: abort, Error: errorClass,
        TraceContext: harness.TraceContext{
            WorkItemID: task.WorkItemID, DispatchID: task.AttemptID,
            BrainMode: task.BrainMode, AgentName: task.AgentName,
        },
    }
    if !s.harness.PostLLM(event) {
        slog.Warn("harness post_llm event not queued", "request_id", requestID, "delivery_id", deliveryID, "abort", abort, "error", errorClass)
    }
    _, sessionID := task.harnessScope()
    s.harness.RecordUsage(harness.Usage{RequestID: requestID, LocalReservationID: task.reservationID,
        TenantID: tenantID, SessionID: sessionID, TaskIdentity: task.harnessIdentity(), MeteredTokens: event.MeteredTokens})
}

func (tc taskContext) harnessIdentity() *taskidentity.Identity {
    if tc.Schema != taskidentity.Schema {
        return nil
    }
    identity := tc.toCostTask()
    identity.Arm = ""
    return identity
}

func (tc taskContext) harnessScope() (graphID, sessionID string) {
    if tc.Schema == taskidentity.Schema {
        // The contract does not carry a graph ID. Never fabricate one from the work item.
        return "", tc.SessionID
    }
    return tc.WorkItemID, tc.WorkItemID
}

func (s *Server) releaseHarnessReservation(ctx context.Context) {
    tc := s.trustedHarnessTask(ctx)
    if s.harness != nil && tc.RequestID != "" {
        _, tenantID, _ := harnessIdentity(ctx)
        _, sessionID := tc.harnessScope()
        s.harness.RecordUsage(harness.Usage{RequestID: tc.RequestID, LocalReservationID: tc.reservationID,
            TenantID: tenantID, SessionID: sessionID, TaskIdentity: tc.harnessIdentity()})
    }
}
