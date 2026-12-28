package server

// RFC-012 stages 2-4 server-side wiring (gateway#805): the harness
// transition header and the warm-prefix feedback loop from response usage.

import (
    "context"
    "crypto/sha256"
    "encoding/hex"
    "encoding/json"
    "log/slog"
    "net/http"
    "strconv"
    "strings"

    "github.com/fusion-gateway/fusion-gateway/internal/adapter"
    "github.com/fusion-gateway/fusion-gateway/internal/middleware"
    "github.com/fusion-gateway/fusion-gateway/internal/ops"
    "github.com/fusion-gateway/fusion-gateway/internal/router"
)

// harnessStateFromReq (#805): RFC stage-4b transition context from the
// calling harness (X-Fusion-Harness-State). Metadata only — it biases
// routing, never authentication or content handling.
func harnessStateFromReq(r *http.Request) string {
    if r == nil {
        return ""
    }
    return strings.ToLower(strings.TrimSpace(r.Header.Get("X-Fusion-Harness-State")))
}

// tierHintFromReq (#820): raw X-Fusion-Tier value; validation/normalization
// happens router-side (normalizeTierHint warns on unknown values).
func tierHintFromReq(r *http.Request) string {
    if r == nil {
        return ""
    }
    return strings.TrimSpace(r.Header.Get("X-Fusion-Tier"))
}

// workloadFromReq (#952): validated X-Fusion-Workload value. Only the four
// governor offload workloads are recognized (grounding / planner / tts /
// asr); anything else routes without workload steering.
func workloadFromReq(r *http.Request) string {
    if r == nil {
        return ""
    }
    switch v := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Fusion-Workload"))); v {
    case "grounding", "planner", "tts", "asr":
        return v
    default:
        return ""
    }
}

// escalationFromReq (#821): parse the X-Fusion-Escalation JSON header
// {"attempt_idx":N,"consecutive_failures":N,"last_error_code":"...",
// "last_error_class":"security"|"operational"}. The values are forwarded
// verbatim; the router applies the trust gate (only trusted-plane callers
// steer) and the #833 fail-closed guard-block gate. Malformed JSON = no
// report, debug-logged.
func escalationFromReq(r *http.Request) (failures int, lastErrCode string, lastErrClass string) {
    if r == nil {
        return 0, "", ""
    }
    raw := strings.TrimSpace(r.Header.Get("X-Fusion-Escalation"))
    if raw == "" {
        return 0, "", ""
    }
    var payload struct {
        AttemptIdx          int    `json:"attempt_idx"`
        ConsecutiveFailures int    `json:"consecutive_failures"`
        LastErrorCode       string `json:"last_error_code"`
        LastErrorClass      string `json:"last_error_class"`
    }
    if err := json.Unmarshal([]byte(raw), &payload); err != nil {
        slog.Debug("malformed X-Fusion-Escalation header ignored", "error", err)
        return 0, "", ""
    }
    if payload.ConsecutiveFailures < 0 {
        return 0, "", ""
    }
    return payload.ConsecutiveFailures, strings.TrimSpace(payload.LastErrorCode), strings.TrimSpace(payload.LastErrorClass)
}

// deadlineFromReq (#823): X-Fusion-Deadline in ms, relative-to-now semantics
// (remaining budget from the moment the gateway reads it). Malformed,
// negative, or oversized values are ignored (0 = no deadline contract).
// Honored from any authenticated caller — steering stays gated by the #800
// allowed set, so it can only narrow the caller's own routing upward.
func deadlineFromReq(r *http.Request) int {
    if r == nil {
        return 0
    }
    raw := strings.TrimSpace(r.Header.Get("X-Fusion-Deadline"))
    if raw == "" {
        return 0
    }
    ms, err := strconv.Atoi(raw)
    if err != nil || ms <= 0 || ms > 24*60*60*1000 {
        slog.Debug("malformed X-Fusion-Deadline header ignored", "value", raw)
        return 0
    }
    return ms
}

// requestClassFromReq (#825): caller-declared traffic class from
// X-Fusion-Request-Class. Only "batch" is actionable (queue-pressure spill
// fires at the base threshold); anything else — interactive, unknown,
// absent — normalizes to "interactive" semantics in the router.
func requestClassFromReq(r *http.Request) string {
    if r == nil {
        return ""
    }
    return strings.TrimSpace(r.Header.Get("X-Fusion-Request-Class"))
}

// prefixHashHeadLen bounds the hashed prompt head (#826): the first N
// bytes of the flattened text carry the system prompt + repo context.
const prefixHashHeadLen = 2048

// prefixHashForText (#826): SHA-256 of the prompt head, hex-encoded.
// Deterministic across sessions — identical system prompts in different
// spaces produce the same hash and converge on the affinity map.
func prefixHashForText(text string) string {
    if text == "" {
        return ""
    }
    head := text
    if len(head) > prefixHashHeadLen {
        head = head[:prefixHashHeadLen]
    }
    sum := sha256.Sum256([]byte(head))
    return hex.EncodeToString(sum[:])
}

// emitEscalationEvent (#821): ops_events trace when the escalation channel
// fires, so the ecosystem can analyze local-failure loops. Metadata only.
func (s *Server) emitEscalationEvent(ctx context.Context, decision *router.RouteDecision) {
    if s.opsEmitter == nil || decision == nil || decision.Reason != "escalation_failure_count" {
        return
    }
    tenantHash := ""
    if lease := middleware.IdentityLeaseFromContext(ctx); lease != nil && lease.TenantID != "" {
        tenantHash = ops.TenantHash(lease.TenantID)
    }
    s.opsEmitter.Emit(ops.Event{
        Source:     "gateway",
        TenantHash: tenantHash,
        EventType:  "routing_escalation",
        Payload: map[string]any{
            "backend": string(decision.Backend),
            "reason":  decision.Reason,
        },
    })
}

// recordWarmPrefix (#805): feed the engine's per-session warm-prefix table
// from the response usage (prompt-cache hit size, #421). No-op without a
// session id or without reported cache hits. A V2.2.1 task-policy no_cache
// binding disables warm-prefix reuse/write-back (prefix reuse is a cache).
func (s *Server) recordWarmPrefix(ctx context.Context, model string, cachedTokens int) {
    if s == nil || cachedTokens <= 0 || model == "" {
        return
    }
    if !warmPrefixAllowed(ctx) {
        return
    }
    spaceID := adapter.SpaceIDFromContext(ctx)
    if spaceID == "" {
        return
    }
    s.router.RecordWarmPrefix(spaceID, model, int64(cachedTokens))
}
