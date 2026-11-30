package server

// #752: traffic-shape feature tests — features stamped at request start land
// on the usage record (Traffic) with session + prefix-overlap signals.

import (
    "net/http"
    "net/http/httptest"
    "strings"
    "testing"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/adapter"
    "github.com/fusion-gateway/fusion-gateway/internal/cost"
    "github.com/fusion-gateway/fusion-gateway/internal/middleware"
    "github.com/fusion-gateway/fusion-gateway/internal/store"
    "github.com/fusion-gateway/fusion-gateway/internal/traffic"
)

func chatTrafficServer(t *testing.T) *Server {
    t.Helper()
    mp := &mockProvider{name: "test-cloud", healthy: true, chatResp: &adapter.ChatResponse{
        ID: "chat-752", Object: "chat.completion", Model: "test-model",
        Usage: adapter.UsageResponse{PromptTokens: 5, CompletionTokens: 3},
    }}
    s := newTestServerWithProvider("test-cloud", mp)
    s.router.SetLocalReady(false)
    s.costTracker = cost.NewTracker(100)
    // newTestServer builds the struct literal directly; production New()
    // always wires the session store.
    s.trafficSessions = traffic.NewStore()
    return s
}

func TestChatCompletions_TrafficFeaturesStamped(t *testing.T) {
    s := chatTrafficServer(t)

    body := `{"model":"test-model","messages":[{"role":"user","content":"hello traffic world"}],"max_tokens":64,"temperature":0.5,"stream":false}`
    req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
    req.Header.Set("X-Fusion-Session-Id", "sess-752")
    // Direct handler call skips the middleware chain — install the request
    // log entry the middleware would create.
    req = middleware.WithRequestLogContext(req, &store.RequestLog{RequestID: "752-1"})
    rec := httptest.NewRecorder()
    s.handleChatCompletions(rec, req)
    if rec.Code != http.StatusOK {
        t.Fatalf("chat code = %d body=%s", rec.Code, rec.Body.String())
    }

    recs, _ := s.costTracker.Ledger("", time.Time{}, time.Now().Add(time.Minute), 0, 10)
    if len(recs) != 1 {
        t.Fatalf("records = %d, want 1", len(recs))
    }
    tf := recs[0].Traffic
    if tf == nil {
        t.Fatalf("usage record carries no traffic features")
    }
    if len(tf.PromptSHA256) != 64 {
        t.Fatalf("prompt sha len = %d", len(tf.PromptSHA256))
    }
    if tf.LengthBucket != "<512" {
        t.Fatalf("bucket = %q", tf.LengthBucket)
    }
    if tf.MaxTokens != 64 || tf.Temperature != 0.5 || tf.Stream {
        t.Fatalf("params wrong: %+v", tf)
    }
    if tf.SessionID != "sess-752" {
        t.Fatalf("session = %q", tf.SessionID)
    }
    if tf.PrefixOverlap != -1 {
        t.Fatalf("first-request overlap = %v, want -1", tf.PrefixOverlap)
    }

    // Second request in the same session with a shared prefix: overlap > 0.
    body2 := `{"model":"test-model","messages":[{"role":"user","content":"hello traffic world again"}],"stream":false}`
    req2 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body2))
    req2.Header.Set("X-Fusion-Session-Id", "sess-752")
    req2 = middleware.WithRequestLogContext(req2, &store.RequestLog{RequestID: "752-2"})
    rec2 := httptest.NewRecorder()
    s.handleChatCompletions(rec2, req2)
    if rec2.Code != http.StatusOK {
        t.Fatalf("second chat code = %d", rec2.Code)
    }
    recs, _ = s.costTracker.Ledger("", time.Time{}, time.Now().Add(time.Minute), 0, 10)
    if len(recs) != 2 {
        t.Fatalf("records after second = %d, want 2", len(recs))
    }
    tf2 := recs[len(recs)-1].Traffic
    if tf2 == nil || tf2.PrefixOverlap <= 0 {
        t.Fatalf("second-request overlap = %+v, want > 0", tf2)
    }
}
