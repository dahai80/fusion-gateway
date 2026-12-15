package router

// Routing decision event emission (#832): one structured event per
// routing decision to the fusion-event UDS bus (topic family gateway.*,
// reserved kinds per fusion-event#19 schema registry). Fire-and-forget —
// a nil sink or a full queue never blocks or fails the routing hot path.

import (
    "context"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/middleware"
)

// RoutingEvent is one routing-decision record. All values are
// metadata-only strings (fusion-event event.publish contract: payload
// values must be strings, 16KB serialized cap — enforced client-side).
type RoutingEvent struct {
    // TraceID is the X-Request-ID of the originating request (replay join
    // key against fg_request_logs / correlation records).
    TraceID string
    // Model is the requested model (post-resolution).
    Model string
    // Tier is the #820 tier label of the picked model ("" when untiered).
    Tier string
    // Reason is the raw routing reason string.
    Reason string
    // TaxonomyReason is NormalizeRoutingReason(Reason) — the frozen
    // closed-set taxonomy value downstream analytics depend on.
    TaxonomyReason string
    // Backend is the decided backend ("local" / "cloud" / "" on rejection).
    Backend string
    // CloudTarget names the cloud provider when Backend == cloud.
    CloudTarget string
    // Adapter is the canary/LoRA adapter override ("" = bare base model).
    Adapter string
    // EscalateFrom is the escalation reason when the #821/#805 channel
    // fired ("" otherwise).
    EscalateFrom string
    // DeadlineMS is the caller's remaining deadline budget (#823, 0 = none).
    DeadlineMS int
    // Outcome is the decide-time outcome hook: "dispatched" on a usable
    // decision, "rejected" when the request is blocked. Completion-side
    // cost/outcome stays in fg_request_logs (join by TraceID).
    Outcome string
}

// RoutingEventSink receives routing-decision events. Implementations must
// be non-blocking and nil-safe.
type RoutingEventSink interface {
    EmitRoutingEvent(ev RoutingEvent) bool
}

// SetRoutingEventSink wires the #832 sink (nil disables emission). Safe
// to call at startup only — no locking on the hot path.
func (e *Engine) SetRoutingEventSink(sink RoutingEventSink) {
    e.routingEventSink = sink
}

// emitRoutingEvent builds and forwards one event for the decision. Never
// blocks: the sink contract is fire-and-forget.
func (e *Engine) emitRoutingEvent(ctx context.Context, req *RouteRequest, decision *RouteDecision) {
    if e.routingEventSink == nil || decision == nil {
        return
    }
    escalateFrom := ""
    if decision.Reason == "escalation_failure_count" || decision.Reason == "harness_degrade_escalation" ||
        decision.Reason == "context_capability_escalation" {
        escalateFrom = decision.Reason
    }
    outcome := "dispatched"
    backend := ""
    if decision.Rejected {
        outcome = "rejected"
    } else {
        backend = string(decision.Backend)
    }
    ev := RoutingEvent{
        TraceID:        middleware.RequestIDFromContext(ctx),
        Model:          req.Model,
        Tier:           decision.Tier,
        Reason:         decision.Reason,
        TaxonomyReason: config.NormalizeRoutingReason(decision.Reason),
        Backend:        backend,
        CloudTarget:    decision.CloudTarget,
        Adapter:        decision.Adapter,
        EscalateFrom:   escalateFrom,
        DeadlineMS:     req.DeadlineMS,
        Outcome:        outcome,
    }
    e.routingEventSink.EmitRoutingEvent(ev)
}
