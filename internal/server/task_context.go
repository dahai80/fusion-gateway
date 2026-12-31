package server

import (
    "context"
    "log/slog"
    "net/http"
    "strings"
    "unicode"
    "unicode/utf8"

    "github.com/google/uuid"

    "github.com/fusion-gateway/fusion-gateway/internal/adapter"
    "github.com/fusion-gateway/fusion-gateway/internal/middleware"
    "github.com/fusion-gateway/fusion-gateway/internal/taskidentity"
)

const (
    taskHeaderSchema    = "X-Fusion-Task-Identity"
    taskHeaderID        = "X-Fusion-Task-Id"
    taskHeaderWorkItem  = "X-Fusion-Work-Item"
    taskHeaderWorkID    = "X-Fusion-Work-Item-Id"
    taskHeaderWorkspace = "X-Fusion-Workspace-Id"
    taskHeaderProject   = "X-Fusion-Project-Id"
    taskHeaderAgentID   = "X-Fusion-Agent-Id"
    taskHeaderSession   = "X-Fusion-Session-Id"
    taskHeaderAttempt   = "X-Fusion-Attempt-Id"
    taskHeaderArm       = "X-Fusion-Arm"
    taskHeaderIdem      = "X-Fusion-Idempotency-Key"
    taskHeaderTrace     = "X-Fusion-Trace-Id"
    taskHeaderOldTrace  = "X-Fusion-Trace"
    taskHeaderAgent     = "X-Fusion-Agent"
    taskHeaderBrainMode = "X-Fusion-Brain-Mode"
    taskHeaderMaxLen    = 256
)

type taskContext struct {
    Schema         string
    OrganizationID string
    TaskID         string
    WorkItemID     string
    WorkspaceID    string
    ProjectID      string
    AgentID        string
    SessionID      string
    AttemptID      string
    IdempotencyKey string
    RequestID      string
    TraceID        string
    Arm            string
    AgentName      string
    BrainMode      string
    declared       bool
    versioned      bool
    invalid        bool
    accepted       bool
    reservationID  string
}

type taskCtxKey struct{}

func parseTaskContext(r *http.Request) taskContext {
    tc := taskContext{}
    has := func(name string) bool { return len(r.Header.Values(name)) != 0 }
    tc.versioned = has(taskHeaderSchema) || has(taskHeaderID) || has(taskHeaderWorkID) || has(taskHeaderWorkspace) || has(taskHeaderAgentID)
    tc.declared = tc.versioned || has(taskHeaderWorkItem) || has(taskHeaderAttempt) || has(taskHeaderIdem) ||
        has(taskHeaderArm) || has(taskHeaderAgent) || has(taskHeaderBrainMode)
    if !tc.declared {
        return tc
    }
    grab := func(name string) string {
        values := r.Header.Values(name)
        if len(values) == 0 {
            return ""
        }
        v := strings.TrimSpace(values[0])
        if len(values) != 1 || v == "" || len(v) > taskHeaderMaxLen || (tc.versioned && !utf8.ValidString(v)) ||
            strings.ContainsRune(v, ',') || strings.ContainsFunc(v, unicode.IsControl) {
            tc.invalid = true
            return ""
        }
        return v
    }
    alias := func(canonical, legacy string) string {
        a, b := grab(canonical), grab(legacy)
        if a != "" && b != "" && a != b {
            tc.invalid = true
        }
        if a != "" {
            return a
        }
        return b
    }
    tc.Schema = grab(taskHeaderSchema)
    tc.TaskID = grab(taskHeaderID)
    tc.WorkItemID = alias(taskHeaderWorkID, taskHeaderWorkItem)
    tc.WorkspaceID = grab(taskHeaderWorkspace)
    tc.ProjectID = grab(taskHeaderProject)
    tc.AgentID = grab(taskHeaderAgentID)
    tc.SessionID = grab(taskHeaderSession)
    tc.AttemptID = grab(taskHeaderAttempt)
    tc.IdempotencyKey = grab(taskHeaderIdem)
    tc.TraceID = alias(taskHeaderTrace, taskHeaderOldTrace)
    tc.Arm = grab(taskHeaderArm)
    tc.AgentName = grab(taskHeaderAgent)
    tc.BrainMode = grab(taskHeaderBrainMode)
    if tc.versioned && has("X-Request-ID") {
        // Validate the original values before request-log middleware can replace them.
        tc.RequestID = grab("X-Request-ID")
        if tc.RequestID != r.Header.Get("X-Request-ID") {
            tc.invalid = true
        }
    }
    return tc
}

func withTaskContext(r *http.Request, tc taskContext) *http.Request {
    return r.WithContext(context.WithValue(r.Context(), taskCtxKey{}, tc))
}

func taskContextFromCtx(ctx context.Context) taskContext {
    tc, _ := ctx.Value(taskCtxKey{}).(taskContext)
    return tc
}

func taskTrusted(keyName string, isMaster bool, trustedKeys []string) bool {
    if isMaster {
        return true
    }
    for _, k := range trustedKeys {
        if k != "" && k == keyName {
            return true
        }
    }
    return false
}

func taskContextForSink(ctx context.Context, keyName string, isMaster bool, trustedKeys []string) taskContext {
    tc := taskContextFromCtx(ctx)
    if tc.accepted {
        return tc
    }
    if tc.WorkItemID == "" || !taskTrusted(keyName, isMaster, trustedKeys) {
        return taskContext{}
    }
    if tc.versioned {
        tc.OrganizationID = middleware.AuthenticatedOrganizationID(ctx)
    } else if p := middleware.PrincipalFromContext(ctx); p != nil && p.Team != nil {
        tc.OrganizationID = p.Team.ID
    }
    if entry := middleware.GetRequestLog(ctx); entry != nil {
        tc.RequestID = entry.RequestID
        if tc.TraceID == "" && tc.Schema == "" {
            tc.TraceID = entry.TraceID
        }
    }
    return tc
}

func admitTaskIdentity(w http.ResponseWriter, r *http.Request, trustedKeys []string) (*http.Request, taskContext, bool) {
    ctx := r.Context()
    raw := taskContextFromCtx(ctx)
    if !raw.declared {
        return r, taskContext{}, true
    }
    p := middleware.PrincipalFromContext(ctx)
    keyName := ""
    if p != nil && p.KeyConfig != nil {
        keyName = p.KeyConfig.Name
    }
    reject := func(status int, category, message string) (*http.Request, taskContext, bool) {
        slog.Warn("task identity rejected", "category", category, "status", status)
        w.Header().Set("Content-Type", "application/json")
        w.WriteHeader(status)
        _, _ = w.Write([]byte(`{"error":{"type":"` + category + `","code":"` + category + `","message":"` + message + `"}}`))
        return r, taskContext{}, false
    }
    if p == nil || !taskTrusted(keyName, p.IsMaster, trustedKeys) {
        return reject(http.StatusForbidden, "denied", "Task attribution requires a trusted caller")
    }
    tc := taskContextForSink(ctx, keyName, p.IsMaster, trustedKeys)
    if raw.invalid || raw.WorkItemID == "" || (raw.versioned && (raw.Schema != taskidentity.Schema ||
        tc.OrganizationID == "" || !utf8.ValidString(tc.OrganizationID) || tc.TaskID == "" || tc.AttemptID == "" || tc.IdempotencyKey == "")) {
        return reject(http.StatusBadRequest, "invalid_input", "Missing or invalid task identity")
    }
    if raw.versioned {
        switch r.URL.Path {
        case "/v1/chat/completions", "/v1/messages", "/v1/responses":
        default:
            return reject(http.StatusBadRequest, "invalid_input", "Task identity is not supported on this endpoint")
        }
    }
    if raw.TraceID != "" {
        r.Header.Set(taskHeaderOldTrace, tc.TraceID)
        w.Header().Set(taskHeaderOldTrace, tc.TraceID)
        if entry := middleware.GetRequestLog(ctx); entry != nil {
            entry.TraceID = tc.TraceID
        }
        r = r.WithContext(adapter.WithFusionHeaders(ctx, r))
    }
    tc.accepted = true
    if tc.versioned {
        tc.reservationID = uuid.NewString()
    }
    return withTaskContext(r, tc), tc, true
}

func taskSettlementProvider(ctx context.Context, backend, provider string) string {
    if taskContextFromCtx(ctx).versioned && provider != "" {
        return provider
    }
    return backend
}

func taskStreamPromptTokens(ctx context.Context, estimated, reported int) int {
    if taskContextFromCtx(ctx).versioned && reported > 0 {
        return reported
    }
    return estimated
}

func deferIncompleteTaskSettlement(ctx context.Context, complete bool) context.Context {
    if !complete && taskContextFromCtx(ctx).versioned {
        return context.WithValue(ctx, attemptJournalIncompleteKey{}, true)
    }
    return ctx
}

func (tc taskContext) toCostTask() *taskidentity.Identity {
    if tc.WorkItemID == "" {
        return nil
    }
    return &taskidentity.Identity{
        Schema: tc.Schema, OrganizationID: tc.OrganizationID, TaskID: tc.TaskID, WorkItemID: tc.WorkItemID,
        WorkspaceID: tc.WorkspaceID, ProjectID: tc.ProjectID, AgentID: tc.AgentID, SessionID: tc.SessionID,
        AttemptID: tc.AttemptID, IdempotencyKey: tc.IdempotencyKey, RequestID: tc.RequestID, TraceID: tc.TraceID, Arm: tc.Arm,
    }
}

func (s *Server) handleShellTaskAwareChat(w http.ResponseWriter, r *http.Request) {
    // Shell sessions do not grant service-key task attribution.
    r = withTaskContext(r, parseTaskContext(r))
    if admitted, _, ok := admitTaskIdentity(w, r, nil); ok {
        s.handleChatCompletions(w, admitted)
    }
}
