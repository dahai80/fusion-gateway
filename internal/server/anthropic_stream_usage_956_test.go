package server

import (
    "context"
    "net/http"
    "net/http/httptest"
    "strings"
    "testing"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/adapter"
    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/middleware"
    "github.com/fusion-gateway/fusion-gateway/internal/router"
    "github.com/fusion-gateway/fusion-gateway/internal/tokenizer"
)

// #956: an anthropic-protocol backend (e.g. the glm-5 cloud target, type:
// anthropic) delivers its authoritative usage on the terminal message_delta
// event. The conversion turns that into a choices-bearing finish chunk with
// inline usage — which the OpenAI-wire relay strips (#853 fail-closed) — so
// a client that asked for stream_options.include_usage received nothing.
// The #915 inline-final capture must also accept anthropic-protocol
// providers, whose usage is spec-defined on that event, so the client gets
// one usage-only frame before [DONE], matching what the engine delivers on
// a direct connection.

var sse956Server = [][]byte{
    []byte(`{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"glm-5","usage":{"input_tokens":10,"output_tokens":0}}}`),
    []byte(`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`),
    []byte(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}`),
    []byte(`{"type":"content_block_stop","index":0}`),
    []byte(`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":49}}`),
    []byte(`{"type":"message_stop"}`),
}

func Test956_HandlerForwardsAnthropicUsageWithClientIncludeUsage(t *testing.T) {
    upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        w.Header().Set("Content-Type", "text/event-stream")
        for _, f := range sse956Server {
            _, _ = w.Write([]byte("event: x\ndata: " + string(f) + "\n\n"))
        }
    }))
    t.Cleanup(upstream.Close)

    s := newTestServerR2()
    t.Cleanup(s.cache.Close)
    s.cfg.Config.Routing.Stream.TerminatorUsage = nil

    provider := adapter.NewAnthropicProvider("glm-5", config.BackendConfig{BaseURL: upstream.URL, APIKey: "test-key"})
    decision := &router.RouteDecision{Backend: router.CloudBackend}
    req := &adapter.ChatRequest{Model: "glm-5", Stream: true, StreamOptions: &adapter.StreamOptions{IncludeUsage: true}}
    ctx := middleware.InjectRequestID(context.Background(), "stream-956")
    rec := httptest.NewRecorder()
    s.handleStreamChat(ctx, rec, provider, req, decision, tokenizer.TokenBudget{InputTokens: 10}, time.Now())

    body := rec.Body.String()
    var usageFrames []string
    for _, line := range strings.Split(body, "\n") {
        data, ok := strings.CutPrefix(line, "data: ")
        if !ok || data == "[DONE]" {
            continue
        }
        if strings.Contains(data, `"usage"`) && strings.Contains(data, `"choices":[]`) {
            usageFrames = append(usageFrames, data)
        }
    }
    if len(usageFrames) != 1 {
        t.Fatalf("expected exactly one usage-only frame before [DONE], got %d in %s", len(usageFrames), body)
    }
    for _, want := range []string{`"prompt_tokens":10`, `"completion_tokens":49`, `"total_tokens":59`} {
        if !strings.Contains(usageFrames[0], want) {
            t.Errorf("usage frame missing %s: %s", want, usageFrames[0])
        }
    }
}
