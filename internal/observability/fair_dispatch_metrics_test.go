package observability

import (
    "net/http"
    "net/http/httptest"
    "strings"
    "testing"
)

func fairMetricsBody(t *testing.T) string {
    t.Helper()
    req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
    rec := httptest.NewRecorder()
    Handler().ServeHTTP(rec, req)
    return rec.Body.String()
}

// TestFairDispatchMetricsWired guards the #847 fair-dispatch observability
// surface: rejection counters (bounded reason labels), shadow divergence
// counter, and queue depth gauges all have live write paths.
func TestFairDispatchMetricsWired(t *testing.T) {
    RecordFairDispatchRejection("queue_full")
    RecordFairDispatchRejection("tenant_queue_full")
    RecordFairDispatchRejection("timeout")
    RecordFairDispatchRejection("accounting_unavailable")
    RecordFairShadowDivergence()
    SetFairQueueGauges("shadow", 3, 2)

    body := fairMetricsBody(t)
    for _, name := range []string{
        "fusion_gateway_fair_dispatch_rejections_total",
        "fusion_gateway_fair_shadow_divergence_total",
        "fusion_gateway_fair_queue_waiters",
        "fusion_gateway_fair_queue_occupied",
    } {
        if !strings.Contains(body, name) {
            t.Fatalf("fair metric %s missing from /metrics", name)
        }
    }
    if !strings.Contains(body, `reason="queue_full"`) {
        t.Fatal("fair rejection metric missing bounded reason label")
    }
    if !strings.Contains(body, `mode="shadow"} 3`) {
        t.Fatal("fair queue waiters gauge not reflecting SetFairQueueGauges")
    }
}

// TestFairQueueGaugesDisabledWritesZero guards that disabling (mode="") zero
// clears the gauges instead of leaving a stale last-seen value.
func TestFairQueueGaugesDisabledWritesZero(t *testing.T) {
    SetFairQueueGauges("enforced", 5, 4)
    SetFairQueueGauges("", 0, 0)
    body := fairMetricsBody(t)
    if !strings.Contains(body, `mode="enforced"} 0`) {
        t.Fatal("disabled fair queue did not zero its gauges")
    }
}
