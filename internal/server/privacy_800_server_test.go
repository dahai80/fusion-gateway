package server

// RFC-012 stage 2b (gateway#800) server-layer tests: the qualified-model
// lock must re-check the privacy allowed set before pinning local→cloud,
// and the routing receipt stamps onto the request-log entry + response header.

import (
    "context"
    "encoding/json"
    "net/http/httptest"
    "strings"
    "testing"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/middleware"
    "github.com/fusion-gateway/fusion-gateway/internal/router"
    "github.com/fusion-gateway/fusion-gateway/internal/store"
)

func pinCtx800(ctx context.Context, localOnly, tainted bool) context.Context {
    return router.WithPrivacyPin(ctx, localOnly, tainted)
}

// TestQualifiedModelLock_PrivacyPinBlocksCloud: a qualified cloud pin cannot
// override a local-only privacy decision (the pin outranks the lock — #800).
func TestQualifiedModelLock_PrivacyPinBlocksCloud(t *testing.T) {
    s := newTestServerIdentity()
    s.cfg.Config.Routing.PrivacyConstraints.Enabled = true
    res := config.ResolveModel("glm-cloud/glm-5", s.cfg.Config.Backends, s.cfg.Config.Models)

    local := &router.RouteDecision{Backend: router.LocalBackend, Reason: "local_ready"}
    pinned := config.WithSnapshot(pinCtx800(context.Background(), true, false), s.cfg)
    locked := s.applyQualifiedModelLock(pinned, res, local)
    if locked.Backend != router.LocalBackend {
        t.Fatalf("privacy pin must keep the local decision, got %+v", locked)
    }

    // Without the pin the same lock converts to cloud (existing AC13).
    locked = s.applyQualifiedModelLock(context.Background(), res,
        &router.RouteDecision{Backend: router.LocalBackend, Reason: "local_ready"})
    if locked.Backend != router.CloudBackend {
        t.Fatalf("without pin the lock must convert to cloud, got %+v", locked)
    }
}

// TestStampRouteReceipt: the receipt lands on the request-log entry and the
// X-Fusion-Route-Receipt response header, metadata-only.
func TestStampRouteReceipt(t *testing.T) {
    req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader("{}"))
    entry := &store.RequestLog{}
    req = middleware.WithRequestLogContext(req, entry)
    ctx := req.Context()
    w := httptest.NewRecorder()

    decision := &router.RouteDecision{
        Backend:    router.LocalBackend,
        Reason:     "local_ready",
        DecideMS:   1.5,
        EstCostUSD: 0.0021,
        Tier:       "L1",
        Receipt: []router.ReceiptEntry{
            {Candidate: "cloud", Verdict: "rejected", Reason: "local_only_pin"},
            {Candidate: "local", Verdict: "picked", Reason: "local_ready"},
        },
    }
    stampRouteReceipt(ctx, w, decision)

    if entry.RouteReceipt == "" {
        t.Fatal("entry.RouteReceipt not stamped")
    }
    if !strings.Contains(entry.RouteReceipt, "local_only_pin") {
        t.Fatalf("receipt lost rejection reason: %s", entry.RouteReceipt)
    }
    hdr := w.Header().Get("X-Fusion-Route-Receipt")
    if hdr == "" {
        t.Fatal("X-Fusion-Route-Receipt header missing")
    }
    var parsed map[string]any
    if err := json.Unmarshal([]byte(hdr), &parsed); err != nil {
        t.Fatalf("receipt not valid JSON: %v", err)
    }
    for _, k := range []string{"decision", "reason", "decide_ms", "receipt", "estimated_cost_usd", "tier"} {
        if _, ok := parsed[k]; !ok {
            t.Fatalf("receipt envelope missing %s: %v", k, parsed)
        }
    }
}
