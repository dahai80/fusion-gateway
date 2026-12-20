package server

// Task-context plane (#790, task-efficiency plan §2): optional work-item
// attribution on correlation and cost records. Accepted ONLY from trusted
// upstream callers — the master key or a key listed in
// correlation.trusted_task_keys. Tenant identity always comes from the
// authenticated principal, never from a bare request header. Requests
// without task context land in the unattributed bucket (countable, never
// guessed via prompt hash or text similarity).

import (
    "context"
    "log/slog"
    "net/http"
    "strings"

    "github.com/fusion-gateway/fusion-gateway/internal/cost"
)

const (
    taskHeaderWorkItem = "X-Fusion-Work-Item"
    taskHeaderAttempt  = "X-Fusion-Attempt-Id"
    taskHeaderArm      = "X-Fusion-Arm"
    taskHeaderIdem     = "X-Fusion-Idempotency-Key"
    // #902 (RFC-012): brain/worker attribution. Accepted from the same
    // trusted callers as the work-item plane; consumed by the post_llm
    // event's TraceContext so the Harness ledger can bucket worker usage
    // separately from the brain. Empty = unattributed (never guessed).
    taskHeaderAgent     = "X-Fusion-Agent"
    taskHeaderBrainMode = "X-Fusion-Brain-Mode"
)

// taskHeaderMaxLen caps each header value; anything longer is ignored —
// these are ids, not free-form labels.
const taskHeaderMaxLen = 256

type taskContext struct {
    WorkItemID     string
    AttemptID      string
    Arm            string
    IdempotencyKey string
    AgentName      string
    BrainMode      string
}

type taskCtxKey struct{}

// parseTaskContext reads the raw task headers off the request. Empty
// WorkItemID = unattributed (the whole plane is header-optional).
func parseTaskContext(r *http.Request) taskContext {
    grab := func(name string) string {
        v := strings.TrimSpace(r.Header.Get(name))
        if v == "" || len(v) > taskHeaderMaxLen {
            return ""
        }
        return v
    }
    return taskContext{
        WorkItemID:     grab(taskHeaderWorkItem),
        AttemptID:      grab(taskHeaderAttempt),
        Arm:            grab(taskHeaderArm),
        IdempotencyKey: grab(taskHeaderIdem),
        AgentName:      grab(taskHeaderAgent),
        BrainMode:      grab(taskHeaderBrainMode),
    }
}

// withTaskContext carries the parsed (pre-trust) task headers into the
// handler chain so the cost sink can consume them from ctx.
func withTaskContext(r *http.Request, tc taskContext) *http.Request {
    return r.WithContext(context.WithValue(r.Context(), taskCtxKey{}, tc))
}

func taskContextFromCtx(ctx context.Context) taskContext {
    tc, _ := ctx.Value(taskCtxKey{}).(taskContext)
    return tc
}

// taskTrusted decides whether the authenticated caller may attribute task
// context: master key, or its key name is whitelisted in
// correlation.trusted_task_keys. Everything else is ignored (with a debug
// trace) so the unattributed bucket stays honest.
func taskTrusted(keyName string, isMaster bool, trustedKeys []string) bool {
    if isMaster || keyName == "master" {
        return true
    }
    for _, k := range trustedKeys {
        if k == keyName {
            return true
        }
    }
    return false
}

// taskContextForSink resolves the task context a record sink may use:
// headers parsed from the request, gated by the caller's trust. Returns
// zero taskContext when untrusted or absent — sinks then record
// unattributed rows and skip idempotency dedup entirely (untrusted idem
// keys must never enter the bounded dedup window).
func taskContextForSink(ctx context.Context, keyName string, isMaster bool, trustedKeys []string) taskContext {
    raw := taskContextFromCtx(ctx)
    if raw.WorkItemID == "" && raw.IdempotencyKey == "" {
        return taskContext{}
    }
    if !taskTrusted(keyName, isMaster, trustedKeys) {
        slog.Debug("task context ignored from untrusted caller",
            "key", keyName, "work_item", raw.WorkItemID)
        return taskContext{}
    }
    return raw
}

// toCostTask converts to the cost-record shape; nil = unattributed.
func (tc taskContext) toCostTask() *cost.TaskContext {
    if tc.WorkItemID == "" {
        return nil
    }
    return &cost.TaskContext{
        WorkItemID: tc.WorkItemID,
        AttemptID:  tc.AttemptID,
        Arm:        tc.Arm,
    }
}
