package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/fusion-gateway/fusion-gateway/internal/adapter"
	"github.com/fusion-gateway/fusion-gateway/internal/config"
	"github.com/fusion-gateway/fusion-gateway/internal/middleware"
)

// CE-2 (context-engineering survey 2026-12-23): cache-write vs cache-read
// split. #421 records cache READS (CachedTokens) but folds cache WRITES
// (cache_creation_input_tokens) into InputTokens with no distinct ledger
// field — a 1.25-2x write vs 0.1x read cost swing the cost reports blur.
// CacheWriteInputTokens must carry the write side on every Anthropic path.

// TestHandleNonStreamAnthropicMessages_UsageLogCacheWriteSplit: non-stream
// /v1/messages must stamp CacheWriteInputTokens from
// cache_creation_input_tokens, alongside the existing CachedTokens read.
func TestHandleNonStreamAnthropicMessages_UsageLogCacheWriteSplit(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, `data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-3","usage":{"input_tokens":100,"output_tokens":1,"cache_creation_input_tokens":200,"cache_read_input_tokens":300}}}`+"\n\n")
		fmt.Fprint(w, `data: {"type":"content_block_start","index":0,"content_block":{"type":"text"}}`+"\n\n")
		fmt.Fprint(w, `data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hello!"}}`+"\n\n")
		fmt.Fprint(w, `data: {"type":"content_block_stop","index":0}`+"\n\n")
		fmt.Fprint(w, `data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"input_tokens":100,"output_tokens":5,"cache_read_input_tokens":300}}`+"\n\n")
		fmt.Fprint(w, `data: {"type":"message_stop"}`+"\n\n")
	}))
	defer ts.Close()

	s := newTestServer()
	p := adapter.NewAnthropicProvider("test-cloud", config.BackendConfig{
		Type: "anthropic", BaseURL: ts.URL, APIKey: "test-key", Enabled: true,
	})
	req := &adapter.AnthropicRequest{Model: "claude-3", MaxTokens: 100}

	httpReq := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	entry := middleware.InitRequestLog(httpReq)
	httpReq = middleware.WithRequestLogContext(httpReq, entry)

	rec := httptest.NewRecorder()
	s.handleNonStreamAnthropicMessages(httpReq.Context(), rec, p, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	if entry.CacheWriteInputTokens != 200 {
		t.Errorf("CacheWriteInputTokens = %d, want 200 (cache_creation_input_tokens)", entry.CacheWriteInputTokens)
	}
	if entry.CachedTokens != 300 {
		t.Errorf("CachedTokens = %d, want 300 (unchanged read accounting)", entry.CachedTokens)
	}
}

// TestHandleStreamAnthropicMessages_UsageLogCacheWriteSplit: stream path
// stamps CacheWriteInputTokens the same way (message_start usage carries
// cache_creation_input_tokens=200 in usageCacheStreamProvider).
func TestHandleStreamAnthropicMessages_UsageLogCacheWriteSplit(t *testing.T) {
	s := newTestServer()
	p := usageCacheStreamProvider{}
	req := &adapter.AnthropicRequest{Model: "claude-3", MaxTokens: 100, Stream: true}

	httpReq := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	entry := middleware.InitRequestLog(httpReq)
	httpReq = middleware.WithRequestLogContext(httpReq, entry)

	rec := httptest.NewRecorder()
	s.handleStreamAnthropicMessages(httpReq.Context(), rec, p, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	if entry.CacheWriteInputTokens != 200 {
		t.Errorf("CacheWriteInputTokens = %d, want 200", entry.CacheWriteInputTokens)
	}
	if entry.CachedTokens != 300 {
		t.Errorf("CachedTokens = %d, want 300", entry.CachedTokens)
	}
}
