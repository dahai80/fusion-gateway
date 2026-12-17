package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fusion-gateway/fusion-gateway/internal/adapter"
)

func masterRequestServer(t *testing.T) (*httptest.Server, <-chan map[string]interface{}) {
	t.Helper()
	bodies := make(chan map[string]interface{}, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" || r.Method != http.MethodPost {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if got := r.Header.Get("Authorization"); got != "Bearer shared-token" {
			t.Errorf("unexpected authorization: %q", got)
		}
		var body map[string]interface{}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request: %v", err)
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		bodies <- body
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"chat-1","object":"chat.completion","choices":[]}`))
	}))
	t.Cleanup(srv.Close)
	return srv, bodies
}

func TestMasterProviderRequestMapping(t *testing.T) {
	srv, bodies := masterRequestServer(t)
	provider := NewMasterChatProvider("master-test", srv.URL, "shared-token", 120*time.Second)
	temperature := 0.25
	maxTokens := 128
	topP := 0.8
	req := &adapter.ChatRequest{
		Model: "qwen3",
		Messages: []adapter.ChatMessage{
			{Role: "system", Content: "be exact"},
			{Role: "user", Content: []interface{}{map[string]interface{}{"type": "text", "text": "hello"}}},
		},
		Temperature: &temperature,
		MaxTokens:   &maxTokens,
		TopP:        &topP,
	}
	if _, err := provider.Chat(context.Background(), req); err != nil {
		t.Fatalf("Chat failed: %v", err)
	}
	body := <-bodies
	if body["model"] != "qwen3" || body["stream"] != false {
		t.Fatalf("model/stream mapping wrong: %#v", body)
	}
	messages, ok := body["messages"].([]interface{})
	if !ok || len(messages) != 2 {
		t.Fatalf("native messages not preserved: %#v", body["messages"])
	}
	second := messages[1].(map[string]interface{})
	content := second["content"].([]interface{})
	if content[0].(map[string]interface{})["text"] != "hello" {
		t.Fatalf("structured content not preserved: %#v", second)
	}
	if body["temperature"] != 0.25 || body["max_tokens"] != float64(128) {
		t.Fatalf("numeric mapping wrong: %#v", body)
	}
	extra, ok := body["extra"].(map[string]interface{})
	if !ok || extra["top_p"] != 0.8 || len(extra) != 1 {
		t.Fatalf("extra.top_p mapping wrong: %#v", body["extra"])
	}
}

func TestMasterProviderRequestOmitsNilNumbers(t *testing.T) {
	srv, bodies := masterRequestServer(t)
	provider := NewMasterChatProvider("master-test", srv.URL, "shared-token", 120*time.Second)
	req := &adapter.ChatRequest{Model: "qwen3", Messages: []adapter.ChatMessage{{Role: "user", Content: "hello"}}}
	if _, err := provider.Chat(context.Background(), req); err != nil {
		t.Fatalf("Chat failed: %v", err)
	}
	body := <-bodies
	for _, field := range []string{"temperature", "max_tokens", "extra"} {
		if _, exists := body[field]; exists {
			t.Errorf("nil field %q must be omitted: %#v", field, body)
		}
	}
}

func TestMasterProviderRequestRejectsUnsupportedFields(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*adapter.ChatRequest)
	}{
		{name: "tools", mutate: func(r *adapter.ChatRequest) { r.Tools = []interface{}{map[string]interface{}{"type": "function"}} }},
		{name: "tool choice", mutate: func(r *adapter.ChatRequest) { r.ToolChoice = "required" }},
		{name: "stop", mutate: func(r *adapter.ChatRequest) { r.Stop = []string{"END"} }},
		{name: "response format", mutate: func(r *adapter.ChatRequest) { r.ResponseFormat = map[string]interface{}{"type": "json_object"} }},
		{name: "grammar", mutate: func(r *adapter.ChatRequest) { r.Grammar = "root ::= \"yes\"" }},
		{name: "grammar backend", mutate: func(r *adapter.ChatRequest) { r.GrammarBackend = "llguidance" }},
		{name: "adapters", mutate: func(r *adapter.ChatRequest) { r.Adapters = "lora-code" }},
		{name: "stream usage", mutate: func(r *adapter.ChatRequest) { r.StreamOptions = &adapter.StreamOptions{IncludeUsage: true} }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var requests atomic.Int64
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				_, _ = w.Write([]byte(`{}`))
			}))
			defer srv.Close()
			provider := NewMasterChatProvider("master-test", srv.URL, "shared-token", 120*time.Second)
			req := &adapter.ChatRequest{Model: "qwen3"}
			tt.mutate(req)
			_, err := provider.Chat(context.Background(), req)
			if !errors.Is(err, ErrMasterUnsupportedCapability) {
				t.Fatalf("expected unsupported-capability error, got %v", err)
			}
			if got := requests.Load(); got != 0 {
				t.Fatalf("unsupported request dispatched %d times", got)
			}
		})
	}
}

func TestMasterProviderRequestAllowsEmptyOptionalFields(t *testing.T) {
	srv, bodies := masterRequestServer(t)
	provider := NewMasterChatProvider("master-test", srv.URL, "shared-token", 120*time.Second)
	req := &adapter.ChatRequest{
		Model:          "qwen3",
		Tools:          []interface{}{},
		ToolChoice:     map[string]interface{}{},
		Stop:           []string{},
		ResponseFormat: map[string]interface{}{},
		Adapters:       []string{},
		StreamOptions:  &adapter.StreamOptions{},
	}
	if _, err := provider.Chat(context.Background(), req); err != nil {
		t.Fatalf("empty optional fields must be accepted: %v", err)
	}
	body := <-bodies
	for _, field := range []string{"tools", "tool_choice", "stop", "response_format", "adapters", "stream_options"} {
		if _, exists := body[field]; exists {
			t.Errorf("empty optional field %q must not be forwarded: %#v", field, body)
		}
	}
}

func TestMasterProviderResponsePreservesNativePayload(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id":"chat-42","object":"chat.completion","created":1765968000,"model":"qwen3",
			"choices":[{"index":0,"message":{"role":"assistant","content":"native answer","extra":"preserve"},"finish_reason":"stop"}],
			"usage":{"prompt_tokens":12,"completion_tokens":3,"total_tokens":15,"prompt_tokens_details":{"cached_tokens":4}}
		}`))
	}))
	defer srv.Close()
	provider := NewMasterChatProvider("master-test", srv.URL, "shared-token", 120*time.Second)
	resp, err := provider.Chat(context.Background(), &adapter.ChatRequest{Model: "qwen3"})
	if err != nil {
		t.Fatalf("Chat failed: %v", err)
	}
	if resp.ID != "chat-42" || len(resp.Choices) != 1 {
		t.Fatalf("native response not preserved: %#v", resp)
	}
	message, ok := resp.Choices[0].Message.(map[string]interface{})
	if !ok || message["content"] != "native answer" || message["extra"] != "preserve" {
		t.Fatalf("native message payload changed: %#v", resp.Choices[0].Message)
	}
	if resp.Usage.TotalTokens != 15 || resp.Usage.CachedTokenCount() != 4 {
		t.Fatalf("usage not preserved: %#v", resp.Usage)
	}
}

func TestMasterProviderResponseHTTPAndDecodeErrors(t *testing.T) {
	for _, tt := range []struct {
		name   string
		status int
		body   string
	}{
		{name: "rate limited", status: http.StatusTooManyRequests, body: `{"detail":"busy"}`},
		{name: "bad gateway", status: http.StatusBadGateway, body: `{"detail":"node failed"}`},
		{name: "decode", status: http.StatusOK, body: `{"id":`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer srv.Close()
			provider := NewMasterChatProvider("master-test", srv.URL, "shared-token", 120*time.Second)
			if _, err := provider.Chat(context.Background(), &adapter.ChatRequest{Model: "qwen3"}); err == nil {
				t.Fatal("expected error")
			}
		})
	}
}

func TestMasterProviderStreamRawUsageAndDone(t *testing.T) {
	const first = `{"id":"chat-stream","object":"chat.completion.chunk","model":"qwen3","choices":[{"index":0,"delta":{"role":"assistant","content":"hello"},"finish_reason":null}]}`
	const usage = `{"id":"chat-stream","object":"chat.completion.chunk","model":"qwen3","choices":[],"usage":{"prompt_tokens":8,"completion_tokens":1,"total_tokens":9}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]interface{}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req["stream"] != true {
			t.Errorf("stream flag not sent: %#v, %v", req, err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, ": keepalive\n\ndata: "+first+"\n\ndata: "+usage+"\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()
	provider := NewMasterChatProvider("master-test", srv.URL, "shared-token", 120*time.Second)
	chunks, err := provider.StreamChat(context.Background(), &adapter.ChatRequest{Model: "qwen3", Stream: true})
	if err != nil {
		t.Fatalf("StreamChat failed: %v", err)
	}
	var got []adapter.StreamChunk
	for chunk := range chunks {
		got = append(got, chunk)
	}
	if len(got) != 3 {
		t.Fatalf("expected content, usage, and DONE chunks, got %d: %#v", len(got), got)
	}
	if string(got[0].Raw) != first || got[0].ID != "chat-stream" {
		t.Fatalf("raw content frame changed: %q", got[0].Raw)
	}
	delta, ok := got[0].Choices[0].Delta.(map[string]interface{})
	if !ok || delta["content"] != "hello" {
		t.Fatalf("content delta not decoded: %#v", got[0].Choices[0].Delta)
	}
	if got[1].Usage == nil || got[1].Usage.TotalTokens != 9 {
		t.Fatalf("usage frame not decoded: %#v", got[1])
	}
	if string(got[2].Raw) != "[DONE]" {
		t.Fatalf("terminal sentinel missing: %q", got[2].Raw)
	}
}

func TestMasterProviderStreamMalformedDataMarksUsageUnreliable(t *testing.T) {
	const good = `{"id":"after-bad","choices":[]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "data: {bad json}\n\ndata: "+good+"\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()
	provider := NewMasterChatProvider("master-test", srv.URL, "shared-token", 120*time.Second)
	chunks, err := provider.StreamChat(context.Background(), &adapter.ChatRequest{Model: "qwen3", Stream: true})
	if err != nil {
		t.Fatalf("StreamChat failed: %v", err)
	}
	var got []adapter.StreamChunk
	for chunk := range chunks {
		got = append(got, chunk)
	}
	if len(got) != 2 || got[0].ID != "after-bad" {
		t.Fatalf("parser did not recover after malformed data: %#v", got)
	}
	if string(got[1].Raw) != "[DONE]" || !got[1].UsageUnreliable {
		t.Fatalf("malformed data must mark terminal usage unreliable: %#v", got[1])
	}
}

func TestMasterProviderStreamBackpressureHonorsCancel(t *testing.T) {
	const chunk = `{"id":"one","choices":[]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, strings.Repeat("data: "+chunk+"\n\n", 128))
	}))
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	provider := NewMasterChatProvider("master-test", srv.URL, "shared-token", 120*time.Second)
	chunks, err := provider.StreamChat(ctx, &adapter.ChatRequest{Model: "qwen3", Stream: true})
	if err != nil {
		t.Fatalf("StreamChat failed: %v", err)
	}
	time.Sleep(20 * time.Millisecond)
	cancel()
	done := make(chan struct{})
	go func() {
		for range chunks {
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("cancellation did not release blocked stream producer")
	}
}

func TestMasterProviderStreamCancelClosesBody(t *testing.T) {
	bodyClosed := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher := w.(http.Flusher)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"id\":\"first\",\"choices\":[]}\n\n")
		flusher.Flush()
		<-r.Context().Done()
		close(bodyClosed)
	}))
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	provider := NewMasterChatProvider("master-test", srv.URL, "shared-token", 120*time.Second)
	chunks, err := provider.StreamChat(ctx, &adapter.ChatRequest{Model: "qwen3", Stream: true})
	if err != nil {
		t.Fatalf("StreamChat failed: %v", err)
	}
	if chunk := <-chunks; chunk.ID != "first" {
		t.Fatalf("first chunk missing: %#v", chunk)
	}
	cancel()
	select {
	case <-bodyClosed:
	case <-time.After(3 * time.Second):
		t.Fatal("cancellation did not close upstream body")
	}
	for range chunks {
	}
}

func TestMasterProviderStreamHTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "busy", http.StatusTooManyRequests)
	}))
	defer srv.Close()
	provider := NewMasterChatProvider("master-test", srv.URL, "shared-token", 120*time.Second)
	if _, err := provider.StreamChat(context.Background(), &adapter.ChatRequest{Model: "qwen3", Stream: true}); err == nil {
		t.Fatal("expected stream establishment error")
	}
}

func TestMasterProviderResponseUnsupportedProviderOperations(t *testing.T) {
	provider := NewMasterChatProvider("master-test", "http://127.0.0.1:1", "shared-token", 120*time.Second)
	if _, err := provider.Embedding(context.Background(), &adapter.EmbeddingRequest{}); !errors.Is(err, ErrMasterUnsupportedCapability) {
		t.Fatalf("embedding must be unsupported: %v", err)
	}
	if _, err := provider.Rerank(context.Background(), &adapter.RerankRequest{}); !errors.Is(err, ErrMasterUnsupportedCapability) {
		t.Fatalf("rerank must be unsupported: %v", err)
	}
	if _, err := provider.ListModels(context.Background()); !errors.Is(err, ErrMasterUnsupportedCapability) {
		t.Fatalf("models must be unsupported until the Master contract exists: %v", err)
	}
}

func TestMasterProviderResponseHealthCheckUsesMasterAPI(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/nodes" || r.Header.Get("Authorization") != "Bearer shared-token" {
			t.Errorf("unexpected health request: %s %s", r.URL.Path, r.Header.Get("Authorization"))
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"nodes":[]}`))
	}))
	defer srv.Close()
	provider := NewMasterChatProvider("master-test", srv.URL, "shared-token", 120*time.Second)
	if err := provider.HealthCheck(context.Background()); err != nil {
		t.Fatalf("HealthCheck failed: %v", err)
	}
}

func TestMasterProviderStreamClientHasNoTotalTimeout(t *testing.T) {
	provider := NewMasterChatProvider("master-test", "http://127.0.0.1:1", "shared-token", 5*time.Second)
	if provider.streamHTTPClient.Timeout != 0 {
		t.Fatalf("stream body must not have a total timeout: %s", provider.streamHTTPClient.Timeout)
	}
	transport := provider.streamHTTPClient.Transport.(*http.Transport)
	if transport.ResponseHeaderTimeout != 5*time.Second {
		t.Fatalf("response header timeout not preserved: %s", transport.ResponseHeaderTimeout)
	}
}
