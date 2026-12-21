package server

// GW-001: native Anthropic requests stamp usage but never invoke
// recordAndCharge — the sink that owns cost analytics, key/team quota
// deduction, task budgets, and prepaid wallets. Outer identity reporting
// still executes, producing inconsistent billing planes. The OpenAI-bridge
// branches delegate to handleStreamChat/handleNonStreamChat which already
// charge, so only the native loops may add the call (double-charge risk).

import (
    "context"
    "net/http"
    "net/http/httptest"
    "testing"

    "github.com/fusion-gateway/fusion-gateway/internal/adapter"
    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/cost"
)

func TestGW001NativeNonStreamChargesUsage(t *testing.T) {
    // handleNonStreamAnthropicMessages always streams upstream internally and
    // aggregates — the test backend must speak SSE, not aggregate JSON.
    ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
        w.Header().Set("Content-Type", "text/event-stream")
        _, _ = w.Write([]byte("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"type\":\"message\",\"role\":\"assistant\",\"usage\":{\"input_tokens\":10}}}\n\n"))
        _, _ = w.Write([]byte("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"Hello!\"}}\n\n"))
        _, _ = w.Write([]byte("event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":5}}\n\n"))
        _, _ = w.Write([]byte("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"))
        w.(http.Flusher).Flush()
    }))
    defer ts.Close()

    s := newTestServer()
    s.costTracker = cost.NewTracker(100)
    p := adapter.NewAnthropicProvider("test-cloud", config.BackendConfig{
        Type: "anthropic", BaseURL: ts.URL, APIKey: "test-key", Enabled: true,
    })
    req := &adapter.AnthropicRequest{Model: "claude-3", MaxTokens: 100}

    rec := httptest.NewRecorder()
    s.handleNonStreamAnthropicMessages(context.Background(), rec, p, req)
    if rec.Code != http.StatusOK {
        t.Fatalf("expected 200, got %d", rec.Code)
    }

    sum := s.costTracker.SummaryByKey("anonymous")
    if sum.TotalRequests != 1 {
        t.Fatalf("native non-stream not metered: requests=%d (GW-001: recordAndCharge missing on native path)", sum.TotalRequests)
    }
    if sum.TotalTokens != 15 {
        t.Fatalf("native non-stream metered wrong usage: tokens=%d, want 15 (10+5)", sum.TotalTokens)
    }
}

func TestGW001NativeStreamChargesUsage(t *testing.T) {
    ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
        w.Header().Set("Content-Type", "text/event-stream")
        _, _ = w.Write([]byte("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"type\":\"message\",\"role\":\"assistant\",\"usage\":{\"input_tokens\":10}}}\n\n"))
        _, _ = w.Write([]byte("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"Hello\"}}\n\n"))
        _, _ = w.Write([]byte("event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":5}}\n\n"))
        _, _ = w.Write([]byte("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"))
        w.(http.Flusher).Flush()
    }))
    defer ts.Close()

    s := newTestServer()
    s.costTracker = cost.NewTracker(100)
    p := adapter.NewAnthropicProvider("test-cloud", config.BackendConfig{
        Type: "anthropic", BaseURL: ts.URL, APIKey: "test-key", Enabled: true,
    })
    req := &adapter.AnthropicRequest{Model: "claude-3", MaxTokens: 100, Stream: true}

    rec := httptest.NewRecorder()
    s.handleStreamAnthropicMessages(context.Background(), rec, p, req)

    sum := s.costTracker.SummaryByKey("anonymous")
    if sum.TotalRequests != 1 {
        t.Fatalf("native stream not metered: requests=%d (GW-001: recordAndCharge missing on native stream path)", sum.TotalRequests)
    }
    if sum.TotalTokens != 15 {
        t.Fatalf("native stream metered wrong usage: tokens=%d, want 15 (10+5)", sum.TotalTokens)
    }
}
