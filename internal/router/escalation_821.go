package router

// Trusted escalation channel (gateway#821): a caller that reports
// consecutive failures (X-Fusion-Escalation via RouteRequest) at or above
// routing.escalation.failure_threshold is steered to cloud so a looping
// local task gets a stronger model instead of burning quota one 200-OK at
// a time. Honored ONLY from the trusted plane (master key or correlation
// trusted_task_keys — the same rule as the #800 data-taint flag): an
// anonymous header must never push traffic onto paid cloud models.
// Transient-error retry stays the caller's job; the gateway acts only on
// the reported count.

import (
    "context"
    "log/slog"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/middleware"
)

// escalationDecision maps a trusted caller's consecutive-failure report
// onto a cloud decision. Nil = no escalation (fall through to the chain).
func (e *Engine) escalationDecision(ctx context.Context, cfg *config.ConfigSnapshot, req *RouteRequest, set allowedSet, receipt *[]ReceiptEntry) *RouteDecision {
    st := cfg.Config.Routing.Escalation
    if !st.Enabled || req.EscalationFailures <= 0 {
        return nil
    }
    threshold := st.FailureThreshold
    if threshold <= 0 {
        threshold = 2
    }
    if req.EscalationFailures < threshold {
        return nil
    }

    // Trust gate: identical shape to the taint resolution in
    // resolveAllowedSet (#800) — principal from the auth middleware ctx.
    keyName := "anonymous"
    isMaster := false
    if kc := middleware.GetAuthKeyConfig(ctx); kc != nil {
        if kc.Name != "" {
            keyName = kc.Name
        }
        isMaster = kc.Name == "master" || middleware.IsMasterKey(ctx)
    }
    if !taskTrustedName(keyName, isMaster, cfg.Config.Correlation.TrustedTaskKeys) {
        slog.Debug("escalation header ignored from untrusted caller", "key", keyName,
            "failures", req.EscalationFailures)
        return nil
    }

    // Guard-block gate (#833): failures classified as security/permission
    // interceptions (fusion-guard deny, HIGH_RISK confirm-deny) are never
    // escalatable — cloud must not become a bypass around a guard block.
    // Fail closed: unproven provenance (no class declaration, unknown error
    // code) is treated as security-classified. Only an explicit
    // "operational" class clears the gate.
    if blocked, reason := escalationGuardBlocked(req.LastErrorCode, req.LastErrorClass); blocked {
        *receipt = append(*receipt, ReceiptEntry{
            Candidate: "cloud",
            Verdict:   "rejected",
            Reason:    reason,
        })
        slog.Warn("escalation channel: cloud steering refused by guard-block gate",
            "model", req.Model, "failures", req.EscalationFailures,
            "last_error_code", req.LastErrorCode, "reason", reason)
        return nil
    }

    if !set.Cloud || !cloudUsable(cfg, req) {
        *receipt = append(*receipt, ReceiptEntry{
            Candidate: "cloud",
            Verdict:   "rejected",
            Reason:    "escalation_cloud_not_allowed",
        })
        return nil
    }
    *receipt = append(*receipt, ReceiptEntry{
        Candidate: "local",
        Verdict:   "rejected",
        Reason:    "escalation_failure_count",
    })
    slog.Info("escalation channel: consecutive failures steer cloud",
        "model", req.Model, "failures", req.EscalationFailures,
        "last_error_code", req.LastErrorCode)
    return &RouteDecision{Backend: CloudBackend, Reason: "escalation_failure_count"}
}
