package server

import (
    "context"
    "errors"
    "fmt"
    "log/slog"
    "net"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/adapter"
    "github.com/fusion-gateway/fusion-gateway/internal/router"
)

type canaryRouteDecisionKey struct{}

func withCanaryRouteDecision(ctx context.Context, decision *router.RouteDecision) context.Context {
    if decision == nil || decision.CanaryGroup == "" {
        return ctx
    }
    return context.WithValue(ctx, canaryRouteDecisionKey{}, decision)
}

func canaryRouteDecisionFromContext(ctx context.Context) *router.RouteDecision {
    decision, _ := ctx.Value(canaryRouteDecisionKey{}).(*router.RouteDecision)
    return decision
}

func canaryDecisionContext(ctx context.Context, decision *router.RouteDecision) context.Context {
    if decision == nil || decision.CanaryGroup == "" {
        return ctx
    }
    canaryAdapter := decision.CanaryAdapter
    if canaryAdapter == "" {
        canaryAdapter = decision.Adapter
    }
    return adapter.WithCanarySelection(ctx, canaryAdapter, decision.CanaryGroup)
}

func canaryRoleHeader(role string) string {
    if len(role) > 64 {
        return ""
    }
    for i, r := range role {
        if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '_' && r != '-' {
            return ""
        }
        if i == 0 && (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') {
            return ""
        }
    }
    return role
}

func (s *Server) recordCanaryAnthropicTerminal(ctx context.Context, req *adapter.AnthropicRequest, complete bool, err error, failureKind string) {
    decision := canaryRouteDecisionFromContext(ctx)
    if decision == nil || req == nil {
        return
    }
    s.recordCanaryTerminal(decision, adapter.AnthropicToOpenAIChatRequest(req), complete, err, failureKind)
}

func (s *Server) recordCanaryTerminal(decision *router.RouteDecision, req *adapter.ChatRequest, complete bool, err error, failureKind string) {
    if decision == nil || req == nil || decision.CanaryGroup == "" || decision.Role == "" || s.router == nil {
        return
    }
    timeout := errors.Is(err, context.DeadlineExceeded)
    var netErr net.Error
    if errors.As(err, &netErr) {
        timeout = timeout || netErr.Timeout()
    }
    failed := err != nil || failureKind != ""
    if failureKind == "" && timeout {
        failureKind = "timeout"
    } else if failureKind == "" && failed {
        failureKind = "upstream_error"
    }
    adapterID := decision.CanaryAdapter
    if adapterID == "" {
        adapterID = decision.Adapter
    }
    event := router.CanaryOutcome{
        Model: req.Model,
        Role: decision.Role,
        Adapter: adapterID,
        Group: decision.CanaryGroup,
        Timestamp: time.Now(),
        Error: failed,
        Timeout: timeout,
        FailureKind: failureKind,
        EvidenceComplete: complete,
    }
    s.router.RecordCanaryOutcome(event)
    slog.Info("canary terminal outcome recorded",
        "model", event.Model, "role", event.Role, "adapter", event.Adapter,
        "group", event.Group, "complete", complete, "failure_kind", failureKind, "timeout", timeout)
}

// canaryCacheIdentity returns the canary identity fragment for cache-key
// scoping (#843): role, canary group, adapter, and generation must isolate
// cached responses so one generation's output never serves another. Returns
// "" for plain stable/legacy traffic, which keeps the historical cache key.
func canaryCacheIdentity(decision *router.RouteDecision) string {
    if decision == nil {
        return ""
    }
    if decision.CanaryGroup == "" && decision.CanaryAdapter == "" && decision.Adapter == "" && decision.Role == "" {
        return ""
    }
    return fmt.Sprintf("role=%s;group=%s;adapter=%s;canary_adapter=%s;gen=%d",
        decision.Role, decision.CanaryGroup, decision.Adapter, decision.CanaryAdapter, decision.CanaryGeneration)
}
