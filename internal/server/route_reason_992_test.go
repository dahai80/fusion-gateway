package server

import (
    "context"
    "net/http"
    "testing"

    "github.com/fusion-gateway/fusion-gateway/internal/middleware"
    "github.com/fusion-gateway/fusion-gateway/internal/router"
    "github.com/fusion-gateway/fusion-gateway/internal/store"
)

func Test992_StampRouteReasonWritesEntry(t *testing.T) {
    entry := &store.RequestLog{}
    r, _ := http.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
    r = r.WithContext(context.Background())
    ctx := middleware.WithRequestLogContext(r, entry).Context()
    stampRouteReason(ctx, &router.RouteDecision{Reason: "P3_token_budget"})
    if entry.RouteReason != "P3_token_budget" {
        t.Fatalf("RouteReason = %q, want P3_token_budget", entry.RouteReason)
    }
}

func Test992_StampRouteReasonNoEntryNoop(t *testing.T) {
    stampRouteReason(context.Background(), &router.RouteDecision{Reason: "P0_breaker_open"})
}

func Test992_StampRouteReasonNilDecisionKeepsExisting(t *testing.T) {
    entry := &store.RequestLog{RouteReason: "mode_local"}
    r, _ := http.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
    ctx := middleware.WithRequestLogContext(r, entry).Context()
    stampRouteReason(ctx, nil)
    if entry.RouteReason != "mode_local" {
        t.Fatalf("RouteReason = %q, want mode_local preserved", entry.RouteReason)
    }
}

func Test992_StampRouteReasonMultimodalDecision(t *testing.T) {
    entry := &store.RequestLog{}
    r, _ := http.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
    ctx := middleware.WithRequestLogContext(r, entry).Context()
    stampRouteReason(ctx, &router.RouteDecision{Reason: "multimodal_local"})
    if entry.RouteReason != "multimodal_local" {
        t.Fatalf("RouteReason = %q", entry.RouteReason)
    }
}
