package server

import (
    "context"
    "log/slog"

    "github.com/fusion-gateway/fusion-gateway/internal/middleware"
    "github.com/fusion-gateway/fusion-gateway/internal/router"
)

// stampRouteReason (#992): copy the routing decision reason into the
// request-log entry so correlation rows (which copy entry.RouteReason)
// carry the actual route decision. The field existed but had no writer,
// leaving route_reason empty on 100% of correlation rows. Nil decision
// and missing entry are both no-ops; an existing reason is never
// overwritten (first decision wins — mirrors the Role stamp convention).
func stampRouteReason(ctx context.Context, decision *router.RouteDecision) {
    if decision == nil || decision.Reason == "" {
        return
    }
    entry := middleware.GetRequestLog(ctx)
    if entry == nil || entry.RouteReason != "" {
        return
    }
    entry.RouteReason = string(decision.Reason)
    slog.Debug("route reason stamped",
        "reason", decision.Reason, "backend", string(decision.Backend))
}
