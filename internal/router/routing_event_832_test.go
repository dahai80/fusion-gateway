package router

// #832 tests: engine emits one routing event per Decide with the frozen
// taxonomy value; nil sink = no-op.

import (
    "context"
    "testing"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/hardware"
    "github.com/fusion-gateway/fusion-gateway/internal/middleware"
)

type captureSink struct {
    events []RoutingEvent
}

func (c *captureSink) EmitRoutingEvent(ev RoutingEvent) bool {
    c.events = append(c.events, ev)
    return true
}

func Test832_EngineEmitsDecideEvent(t *testing.T) {
    cfg := escalationSnapshot(t)
    hw := hardware.NewCollector(&cfg.Config.Hardware)
    e := NewEngine(cfg, hw)
    e.SetLocalReady(true)
    sink := &captureSink{}
    e.SetRoutingEventSink(sink)

    ctx := middleware.InjectRequestID(context.Background(), "req-abc")
    dec := e.Decide(ctx, &RouteRequest{Model: "glm-5"})
    if dec == nil {
        t.Fatal("decision expected")
    }
    if len(sink.events) != 1 {
        t.Fatalf("expected exactly 1 routing event, got %d", len(sink.events))
    }
    ev := sink.events[0]
    if ev.TraceID != "req-abc" {
        t.Fatalf("trace_id must carry X-Request-ID, got %q", ev.TraceID)
    }
    if ev.Model != "glm-5" || ev.Backend != string(dec.Backend) || ev.Reason != dec.Reason {
        t.Fatalf("event must mirror the decision: %+v vs %+v", ev, dec)
    }
    if ev.TaxonomyReason != config.NormalizeRoutingReason(dec.Reason) {
        t.Fatalf("taxonomy mismatch: %q", ev.TaxonomyReason)
    }
    if ev.Outcome != "dispatched" {
        t.Fatalf("dispatched decision outcome, got %q", ev.Outcome)
    }
}

func Test832_NilSinkNoOp(t *testing.T) {
    cfg := escalationSnapshot(t)
    hw := hardware.NewCollector(&cfg.Config.Hardware)
    e := NewEngine(cfg, hw)
    e.SetLocalReady(true)
    // No sink wired: must not panic, must route normally.
    if dec := e.Decide(context.Background(), &RouteRequest{Model: "glm-5"}); dec == nil {
        t.Fatal("nil sink must not break routing")
    }
}

func Test832_TaxonomyNormalizationClosedSet(t *testing.T) {
    if config.NormalizeRoutingReason("kv_footprint_exceeded") != "kv_footprint_exceeded" {
        t.Fatal("known reason must pass through")
    }
    if config.NormalizeRoutingReason("canary_sampled") != "canary_sampled" {
        t.Fatal("canary reasons must be in the taxonomy")
    }
    if config.NormalizeRoutingReason("brand_new_reason_xyz") != "other" {
        t.Fatal("unknown reasons must normalize to other")
    }
    if len(config.RoutingReasonTaxonomy) < 40 {
        t.Fatalf("taxonomy unexpectedly small: %d", len(config.RoutingReasonTaxonomy))
    }
    for _, r := range []string{"local_priority", "queue_sla_spillover", "escalation_failure_count",
        "tier_hint_advisor", "harness_degrade_escalation", "memory_overload", "deadline_unreachable"} {
        if config.NormalizeRoutingReason(r) == "other" {
            t.Fatalf("reason %q must be in the frozen taxonomy", r)
        }
    }
}
