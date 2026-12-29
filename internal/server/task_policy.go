package server

// V2.2.1 execution-gateway trusted task-policy enforcement (server side).
//
// A commercial run's inference request may carry a X-Fusion-Task-Policy
// binding. The binding is only honored from trusted callers (master key or
// correlation.trusted_task_keys — the #790 trust plane); anything else is a
// forged policy attempt and fails closed with 403. A request without the
// header is ordinary chat and is untouched.
//
// Enforcement points:
//   - parse + validate fail closed before any provider selection
//     (no_llm returns here, before routing)
//   - the resolved routing decision is re-checked against the binding
//     before any provider traffic (route verified after selection)
//   - no_cache forces the exact-cache bypass (exact Get/Set, semantic
//     search/store) and disables warm-prefix reuse/write-back

import (
    "context"
    "log/slog"
    "net/http"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/middleware"
    "github.com/fusion-gateway/fusion-gateway/internal/router"
    "github.com/fusion-gateway/fusion-gateway/internal/taskpolicy"
)

type taskPolicyNoCacheKey struct{}

// withTaskPolicyNoCache marks the context so every cache site treats this
// request as uncachable — a commercial binding's no_cache is a physical
// behavior, not a metadata label.
func withTaskPolicyNoCache(ctx context.Context, b taskpolicy.Binding) context.Context {
    return context.WithValue(ctx, taskPolicyNoCacheKey{}, b)
}

// taskPolicyNoCacheActive reports whether a no_cache binding is enforced on
// this request (audit visibility only).
func taskPolicyNoCacheActive(ctx context.Context) bool {
    b, _ := ctx.Value(taskPolicyNoCacheKey{}).(taskpolicy.Binding)
    return b.NoCache
}

// taskPolicyBinding returns the binding carried on the context, or nil.
func taskPolicyBinding(ctx context.Context) *taskpolicy.Binding {
    b, _ := ctx.Value(taskPolicyNoCacheKey{}).(taskpolicy.Binding)
    if b.NoCache && b.RunID != "" {
        return &b
    }
    return nil
}

// warmPrefixAllowed reports whether warm-prefix reuse/write-back may run —
// a no_cache binding disables it (prefix reuse is a cache).
func warmPrefixAllowed(ctx context.Context) bool {
    return !taskPolicyNoCacheActive(ctx)
}

// writeTaskPolicyRejection answers fail-closed with a stable JSON shape.
func writeTaskPolicyRejection(w http.ResponseWriter, code int, reason string) {
    w.Header().Set("Content-Type", "application/json")
    w.WriteHeader(code)
    _, _ = w.Write([]byte(`{"error":{"message":"` + reason + `","type":"task_policy_rejected"}}`))
}

// taskPolicyPreAdmit parses, trusts, and validates the binding BEFORE any
// provider selection: no_llm returns here, forged or invalid bindings fail
// closed here. Returns nil when the request carries no binding (ordinary
// chat) or when it was rejected (response already written).
func taskPolicyPreAdmit(w http.ResponseWriter, r *http.Request, ctx context.Context) *taskpolicy.Binding {
    return taskPolicyPreAdmitWithKeys(w, r, ctx, trustedTaskKeysFromSnapshot())
}

func trustedTaskKeysFromSnapshot() []string {
    if snap := config.GetSnapshot(); snap != nil {
        return snap.Config.Correlation.TrustedTaskKeys
    }
    return nil
}

func taskPolicyPreAdmitWithKeys(w http.ResponseWriter, r *http.Request, ctx context.Context, trustedKeys []string) *taskpolicy.Binding {
    raw := r.Header.Get(taskpolicy.HeaderTaskPolicy)
    if raw == "" {
        return nil
    }
    keyName := "anonymous"
    isMaster := middleware.IsMasterKey(ctx)
    if kc := middleware.GetAuthKeyConfig(ctx); kc != nil {
        if kc.Name != "" {
            keyName = kc.Name
        }
        if kc.Name == "master" {
            isMaster = true
        }
    }
    if !middlewareTaskTrusted(keyName, isMaster, trustedKeys) {
        slog.Warn("task policy rejected: forged binding from untrusted caller", "key", keyName)
        writeTaskPolicyRejection(w, http.StatusForbidden, "task policy rejected: bindings are only honored from trusted callers — a self-asserted policy is never admitted")
        return nil
    }
    binding, err := taskpolicy.ParseHeader(raw)
    if err != nil {
        slog.Warn("task policy rejected: invalid binding", "key", keyName, "error", err)
        writeTaskPolicyRejection(w, http.StatusForbidden, "task policy rejected: "+err.Error())
        return nil
    }
    // no_llm returns before provider selection: nothing downstream runs.
    if binding.ModelScope == taskpolicy.ScopeNoLLM {
        slog.Warn("task policy rejected: no_llm admits no provider traffic", "run", binding.RunID)
        writeTaskPolicyRejection(w, http.StatusForbidden,
            "task policy rejected: model_scope no_llm returns before provider selection — no backend is reachable for this run")
        return nil
    }
    return &binding
}

// taskPolicyRouteCheck verifies the actual routing decision against the
// binding AFTER selection, BEFORE any provider traffic. false = rejected
// (response already written).
func taskPolicyRouteCheck(w http.ResponseWriter, binding *taskpolicy.Binding, decision router.RouteDecision) bool {
    if binding == nil {
        return true
    }
    if err := taskpolicy.CheckRoute(*binding, decision.Backend, decision.CloudTarget); err != nil {
        slog.Warn("task policy rejected: route mismatch", "run", binding.RunID, "backend", string(decision.Backend))
        writeTaskPolicyRejection(w, http.StatusForbidden, "task policy rejected: "+err.Error())
        return false
    }
    return true
}

// taskPolicyAdmitWithKeys enforces the binding against the (already
// resolved) routing decision. trustedKeys comes from the caller so tests
// and non-default snapshots can inject it. Returns nil when the request
// carries no binding (ordinary chat) or when it was rejected (response
// already written).
func taskPolicyAdmitWithKeys(w http.ResponseWriter, r *http.Request, ctx context.Context, decision router.RouteDecision, trustedKeys []string) *taskpolicy.Binding {
    binding := taskPolicyPreAdmitWithKeys(w, r, ctx, trustedKeys)
    if binding == nil {
        return nil
    }
    if !taskPolicyRouteCheck(w, binding, decision) {
        return nil
    }
    return binding
}

// middlewareTaskTrusted mirrors the #790/#800 trust rule locally so this
// file stays self-contained (server.taskTrusted is unexported there too).
func middlewareTaskTrusted(keyName string, isMaster bool, trustedKeys []string) bool {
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

// taskPolicyAdmit resolves trustedKeys from the global config snapshot and
// delegates to taskPolicyAdmitWithKeys.
func taskPolicyAdmit(w http.ResponseWriter, r *http.Request, ctx context.Context, decision router.RouteDecision) *taskpolicy.Binding {
    return taskPolicyAdmitWithKeys(w, r, ctx, decision, trustedTaskKeysFromSnapshot())
}

// taskQuota is the process-wide daily quota ledger for commercial runs.
// Counted per (tenant, run, UTC day); subtasks, retries, fallbacks, and
// summaries all charge the same binding.
var taskQuota = taskpolicy.NewDailyQuota()

// taskPolicyChargeQuota pre-charges the request's estimated tokens against
// the binding's max_daily_tokens BEFORE any provider traffic. false =
// exhausted (response already written, 403).
func (s *Server) taskPolicyChargeQuota(w http.ResponseWriter, binding taskpolicy.Binding, estimatedTokens int64) bool {
    if binding.MaxDailyTokens <= 0 {
        return true
    }
    day := time.Now().UTC().Format("2006-01-02")
    if err := taskQuota.Charge(binding, day, estimatedTokens); err != nil {
        slog.Warn("task policy rejected: daily quota exhausted", "run", binding.RunID, "error", err)
        writeTaskPolicyRejection(w, http.StatusForbidden, "task policy rejected: "+err.Error())
        return false
    }
    return true
}
