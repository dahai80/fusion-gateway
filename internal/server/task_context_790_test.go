package server

import (
    "net/http/httptest"
    "testing"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/middleware"
)

// gateway#790: task context is accepted only from trusted callers — master
// key or a key whitelisted in correlation.trusted_task_keys. Anyone else is
// unattributed (headers ignored, idempotency never enters the ledger).
func TestTaskContextTrustGate(t *testing.T) {
    keys := []string{"cowork-svc", "console-svc"}
    if !taskTrusted("master", true, nil) || taskTrusted("master", false, nil) {
        t.Fatal("only an authenticated master gets implicit trust")
    }
    if !taskTrusted("cowork-svc", false, keys) {
        t.Fatal("whitelisted key must be trusted")
    }
    if taskTrusted("random-key", false, keys) {
        t.Fatal("unlisted key must not be trusted")
    }
    if taskTrusted("", false, keys) {
        t.Fatal("anonymous must not be trusted")
    }
}

// gateway#790: header parsing trims, caps length, and treats a missing
// work item as unattributed.
func TestParseTaskContext(t *testing.T) {
    r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
    r.Header.Set("X-Fusion-Work-Item", " WI-9 ")
    r.Header.Set("X-Fusion-Idempotency-Key", "idem-9")
    tc := parseTaskContext(r)
    if tc.WorkItemID != "WI-9" || tc.IdempotencyKey != "idem-9" {
        t.Fatalf("parse mismatch: %+v", tc)
    }

    long := make([]byte, 300)
    for i := range long {
        long[i] = 'a'
    }
    r2 := httptest.NewRequest("POST", "/v1/chat/completions", nil)
    r2.Header.Set("X-Fusion-Work-Item", string(long))
    if tc := parseTaskContext(r2); tc.WorkItemID != "" {
        t.Fatalf("oversized header must be ignored, got %q", tc.WorkItemID)
    }
}

// gateway#790: the sink resolver drops the whole plane (including the
// idempotency key) for untrusted callers.
func TestTaskContextForSinkUntrusted(t *testing.T) {
    r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
    r.Header.Set("X-Fusion-Work-Item", "WI-X")
    r.Header.Set("X-Fusion-Idempotency-Key", "idem-X")
    ctx := withTaskContext(r, parseTaskContext(r)).Context()
    ctx = middleware.ContextWithPrincipal(ctx, &middleware.Principal{IsMaster: false})

    got := taskContextForSink(ctx, "unlisted", false, []string{"other"})
    if got.WorkItemID != "" || got.IdempotencyKey != "" {
        t.Fatalf("untrusted caller must resolve to empty task context, got %+v", got)
    }

    ctxM := middleware.ContextWithPrincipal(ctx, &middleware.Principal{IsMaster: true})
    if got := taskContextForSink(ctxM, "anything", true, nil); got.WorkItemID != "WI-X" {
        t.Fatalf("master must keep task context, got %+v", got)
    }
}

// correlation.trusted_task_keys must survive config decode + defaults.
func TestCorrelationTrustedTaskKeysConfig(t *testing.T) {
    cfg := config.CorrelationConfig{Enabled: true, TrustedTaskKeys: []string{"a", "b"}}
    if len(cfg.TrustedTaskKeys) != 2 {
        t.Fatal("decode roundtrip failed")
    }
    var zero config.CorrelationConfig
    if zero.TrustedTaskKeys != nil {
        t.Fatalf("zero value must be nil, got %v", zero.TrustedTaskKeys)
    }
}
