package adapter

import (
    "context"
    "errors"
    "io"
    "strings"
    "sync"
    "testing"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/observability"
)

type mockProvider struct {
    name      string
    streamErr error
    chunks    []StreamChunk
    chatResp  *ChatResponse
}

func (m *mockProvider) Name() string                                  { return m.name }
func (m *mockProvider) HealthCheck(ctx context.Context) error         { return nil }
func (m *mockProvider) ListModels(ctx context.Context) ([]ModelInfo, error) {
    return nil, nil
}
func (m *mockProvider) Chat(ctx context.Context, req *ChatRequest) (*ChatResponse, error) {
    if m.chatResp != nil {
        return m.chatResp, nil
    }
    return &ChatResponse{}, nil
}
func (m *mockProvider) Embedding(ctx context.Context, req *EmbeddingRequest) (*EmbeddingResponse, error) {
    return &EmbeddingResponse{}, nil
}
func (m *mockProvider) Rerank(ctx context.Context, req *RerankRequest) (*RerankResponse, error) {
    return &RerankResponse{}, nil
}
func (m *mockProvider) StreamChat(ctx context.Context, req *ChatRequest) (<-chan StreamChunk, error) {
    if m.streamErr != nil {
        return nil, m.streamErr
    }
    ch := make(chan StreamChunk, len(m.chunks))
    for _, c := range m.chunks {
        ch <- c
    }
    close(ch)
    return ch, nil
}

func Test857_StreamRouteHealthRequiresFinishedContent(t *testing.T) {
    finish := "stop"
    for _, tc := range []struct {
        name   string
        chunks []StreamChunk
        want   bool
    }{
        {name: "map string content", chunks: []StreamChunk{
            {Choices: []ChoiceDelta{{Delta: map[string]string{"content": "ok"}}}},
            {Choices: []ChoiceDelta{{FinishReason: &finish}}},
        }, want: true},
        {name: "map any content", chunks: []StreamChunk{
            {Choices: []ChoiceDelta{{Delta: map[string]any{"content": "ok"}}}},
            {Choices: []ChoiceDelta{{FinishReason: &finish}}},
        }, want: true},
        {name: "tool call response", chunks: []StreamChunk{
            {Choices: []ChoiceDelta{{Delta: map[string]any{"tool_calls": []any{map[string]any{"id": "call-1"}}}}}},
            {Choices: []ChoiceDelta{{FinishReason: &finish}}},
        }, want: true},
        {name: "map string tool calls", chunks: []StreamChunk{
            {Choices: []ChoiceDelta{{Delta: map[string]string{"tool_calls": `[{"id":"call-1"}]`}}}},
            {Choices: []ChoiceDelta{{FinishReason: &finish}}},
        }, want: true},
        {name: "empty tool calls", chunks: []StreamChunk{
            {Choices: []ChoiceDelta{{Delta: map[string]any{"tool_calls": []any{}}}}},
            {Choices: []ChoiceDelta{{FinishReason: &finish}}},
        }, want: false},
        {name: "truncated content", chunks: []StreamChunk{
            {Choices: []ChoiceDelta{{Delta: map[string]any{"content": "partial"}, FinishReason: func() *string { value := "length"; return &value }()}}},
        }, want: false},
        {name: "empty interrupted stream", want: false},
        {name: "multi choice one truncation", chunks: []StreamChunk{
            {Choices: []ChoiceDelta{{Index: 0, Delta: map[string]any{"content": "partial"}}}},
            {Choices: []ChoiceDelta{{Index: 0, FinishReason: func() *string { value := "length"; return &value }()}}},
            {Choices: []ChoiceDelta{{Index: 1, Delta: map[string]any{"content": "done"}, FinishReason: &finish}}},
        }, want: true},
        {name: "multi choice all truncated", chunks: []StreamChunk{
            {Choices: []ChoiceDelta{{Index: 0, Delta: map[string]any{"content": "partial"}, FinishReason: func() *string { value := "length"; return &value }()}}},
            {Choices: []ChoiceDelta{{Index: 1, Delta: map[string]any{"content": "partial"}, FinishReason: func() *string { value := "length"; return &value }()}}},
        }, want: false},
        {name: "multi choice cross index does not combine", chunks: []StreamChunk{
            {Choices: []ChoiceDelta{{Index: 0, Delta: map[string]any{"content": "partial"}, FinishReason: func() *string { value := "length"; return &value }()}}},
            {Choices: []ChoiceDelta{{Index: 1, FinishReason: &finish}}},
        }, want: false},
        {name: "multi choice same index healthy", chunks: []StreamChunk{
            {Choices: []ChoiceDelta{{Index: 0, Delta: map[string]any{"content": "done"}, FinishReason: &finish}}},
            {Choices: []ChoiceDelta{{Index: 1, Delta: map[string]any{"content": "partial"}, FinishReason: func() *string { value := "length"; return &value }()}}},
        }, want: true},
        {name: "error after terminal without recovery", chunks: []StreamChunk{
            {Choices: []ChoiceDelta{{Delta: map[string]any{"content": "done"}, FinishReason: &finish}}},
            {Error: []byte(`{"message":"upstream failed"}`)},
        }, want: false},
    } {
        t.Run(tc.name, func(t *testing.T) {
            rec := &outcomeRecorder{}
            SetCloudOutcomeRecorder(rec)
            t.Cleanup(func() { SetCloudOutcomeRecorder(nil) })
            mp := &mockProvider{name: "mock-cloud", chunks: tc.chunks}
            req := &ChatRequest{Model: "upstream-v2"}
            if tc.name == "map string content" {
                req.RouteHealthModel = "flash"
            }
            stream, err := WrapCloudTracking(mp).StreamChat(context.Background(), req)
            if err != nil {
                t.Fatal(err)
            }
            for range stream {
            }
            if len(rec.routeOutcomes) != 1 || rec.routeOutcomes[0].ok != tc.want {
                t.Fatalf("route health = %+v, want ok=%v", rec.routeOutcomes, tc.want)
            }
            if tc.name == "map string content" && rec.routeOutcomes[0].model != "flash" {
                t.Fatalf("mapped request recorded upstream model key: %+v", rec.routeOutcomes[0])
            }
        })
    }
}

func Test857_EmptyNonStreamResponseIsNotRouteHealth(t *testing.T) {
    for _, tc := range []struct {
        name string
        resp *ChatResponse
        want bool
    }{
        {name: "empty choices", resp: &ChatResponse{}, want: false},
        {name: "empty message", resp: &ChatResponse{Choices: []ChatChoice{{FinishReason: "stop", Message: map[string]any{"role": "assistant", "content": ""}}}}, want: false},
        {name: "content", resp: &ChatResponse{Choices: []ChatChoice{{FinishReason: "stop", Message: map[string]any{"role": "assistant", "content": "ok"}}}}, want: true},
        {name: "tool call", resp: &ChatResponse{Choices: []ChatChoice{{FinishReason: "tool_calls", Message: map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{"id": "call-1"}}}}}}, want: true},
        {name: "empty tool calls", resp: &ChatResponse{Choices: []ChatChoice{{FinishReason: "tool_calls", Message: map[string]any{"role": "assistant", "tool_calls": []any{}}}}}, want: false},
        {name: "empty structured content", resp: &ChatResponse{Choices: []ChatChoice{{FinishReason: "stop", Message: map[string]any{"role": "assistant", "content": []any{}}}}}, want: false},
        {name: "truncated content", resp: &ChatResponse{Choices: []ChatChoice{{FinishReason: "length", Message: map[string]any{"role": "assistant", "content": "partial"}}}}, want: false},
    } {
        t.Run(tc.name, func(t *testing.T) {
            rec := &outcomeRecorder{}
            SetCloudOutcomeRecorder(rec)
            t.Cleanup(func() { SetCloudOutcomeRecorder(nil) })
            _, err := WrapCloudTracking(&mockProvider{name: "mock-cloud", chatResp: tc.resp}).Chat(context.Background(), &ChatRequest{Model: "flash"})
            if err != nil {
                t.Fatal(err)
            }
            if len(rec.routeOutcomes) != 1 || rec.routeOutcomes[0].ok != tc.want {
                t.Fatalf("route health = %+v, want ok=%v", rec.routeOutcomes, tc.want)
            }
        })
    }
}
func Test857_CanceledNonStreamResponseIsNotRouteHealth(t *testing.T) {
    rec := &outcomeRecorder{}
    SetCloudOutcomeRecorder(rec)
    t.Cleanup(func() { SetCloudOutcomeRecorder(nil) })
    response := &ChatResponse{Choices: []ChatChoice{{FinishReason: "stop", Message: map[string]any{"role": "assistant", "content": "ok"}}}}
    ctx, cancel := context.WithCancel(context.Background())
    cancel()
    _, err := WrapCloudTracking(&mockProvider{name: "mock-cloud", chatResp: response}).Chat(ctx, &ChatRequest{Model: "flash"})
    if err != nil {
        t.Fatal(err)
    }
    if len(rec.routeOutcomes) != 1 || rec.routeOutcomes[0].ok {
        t.Fatalf("canceled response recorded healthy route: %+v", rec.routeOutcomes)
    }
}

func resetCloudInFlight() {
    observability.UpdateInFlight("cloud", 0)
}

// TestEI6_WrapChatBalanced guards that a wrapped cloud provider inc's on Chat
// entry and dec's on return — CloudInFlight must return to its baseline after
// the call, never leaking an in-flight slot.
func TestEI6_WrapChatBalanced(t *testing.T) {
    resetCloudInFlight()
    wrapped := WrapCloudTracking(&mockProvider{name: "mock-cloud"})
    _, err := wrapped.Chat(context.Background(), &ChatRequest{})
    if err != nil {
        t.Fatalf("unexpected chat error: %v", err)
    }
    if got := observability.CloudInFlight(); got != 0 {
        t.Fatalf("EI6: cloud in-flight must return to 0 after Chat, got %d (slot leak)", got)
    }
}

// TestEI6_WrapStreamChatErrorDecs guards that a StreamChat returning an error
// dec's immediately — no drain goroutine started, no slot leak.
func TestEI6_WrapStreamChatErrorDecs(t *testing.T) {
    resetCloudInFlight()
    wrapped := WrapCloudTracking(&mockProvider{name: "mock-cloud", streamErr: errors.New("upstream 502")})
    _, err := wrapped.StreamChat(context.Background(), &ChatRequest{})
    if err == nil {
        t.Fatal("expected stream error")
    }
    if got := observability.CloudInFlight(); got != 0 {
        t.Fatalf("EI6: cloud in-flight must be 0 after StreamChat error, got %d (slot leak)", got)
    }
}

// TestEI6_WrapStreamChatDrainsOnClose guards that a StreamChat returning a
// channel dec's only when the channel is drained/closed — the in-flight slot
// is held for the stream's lifetime, mirroring the cluster node_adapter
// pattern. This is the EI6 lifecycle fix: inc on entry, dec on stream end.
func TestEI6_WrapStreamChatDrainsOnClose(t *testing.T) {
    resetCloudInFlight()
    // Use a channel the test controls so we can assert the slot is held
    // mid-stream and released on close.
    ctrlCh := make(chan StreamChunk, 1)
    mp := &controllableStreamProvider{name: "mock-cloud", ch: ctrlCh}
    wrapped := WrapCloudTracking(mp)

    _, err := wrapped.StreamChat(context.Background(), &ChatRequest{})
    if err != nil {
        t.Fatalf("unexpected stream error: %v", err)
    }

    // Slot must be HELD while the stream channel is still open.
    if got := observability.CloudInFlight(); got != 1 {
        t.Fatalf("EI6: cloud in-flight must be 1 while stream open, got %d", got)
    }

    // Closing the stream channel triggers the drain goroutine to dec.
    close(ctrlCh)

    // Give the drain goroutine a moment to observe the close.
    deadline := time.Now().Add(time.Second)
    for time.Now().Before(deadline) {
        if observability.CloudInFlight() == 0 {
            return
        }
        time.Sleep(5 * time.Millisecond)
    }
    t.Fatalf("EI6: cloud in-flight must return to 0 after stream closed, got %d (slot leak)", observability.CloudInFlight())
}

type controllableStreamProvider struct {
    name string
    ch   chan StreamChunk
}

func (m *controllableStreamProvider) Name() string                                  { return m.name }
func (m *controllableStreamProvider) HealthCheck(ctx context.Context) error         { return nil }
func (m *controllableStreamProvider) ListModels(ctx context.Context) ([]ModelInfo, error) {
    return nil, nil
}
func (m *controllableStreamProvider) Chat(ctx context.Context, req *ChatRequest) (*ChatResponse, error) {
    return &ChatResponse{}, nil
}
func (m *controllableStreamProvider) Embedding(ctx context.Context, req *EmbeddingRequest) (*EmbeddingResponse, error) {
    return &EmbeddingResponse{}, nil
}
func (m *controllableStreamProvider) Rerank(ctx context.Context, req *RerankRequest) (*RerankResponse, error) {
    return &RerankResponse{}, nil
}
func (m *controllableStreamProvider) StreamChat(ctx context.Context, req *ChatRequest) (<-chan StreamChunk, error) {
    return m.ch, nil
}

// TestEI6_WrapEmbeddingRerankBalanced guards Embedding and Rerank paths inc/dec
// the same as Chat — all inference entry points are tracked, not just chat.
func TestEI6_WrapEmbeddingRerankBalanced(t *testing.T) {
    resetCloudInFlight()
    wrapped := WrapCloudTracking(&mockProvider{name: "mock-cloud"})
    var wg sync.WaitGroup
    wg.Add(2)
    go func() {
        defer wg.Done()
        _, _ = wrapped.Embedding(context.Background(), &EmbeddingRequest{})
    }()
    go func() {
        defer wg.Done()
        _, _ = wrapped.Rerank(context.Background(), &RerankRequest{})
    }()
    wg.Wait()
    if got := observability.CloudInFlight(); got != 0 {
        t.Fatalf("EI6: cloud in-flight must return to 0 after Embedding+Rerank, got %d (slot leak)", got)
    }
}

// mockMessagesProvider is a Provider that ALSO implements MessagesProvider
// (the native Anthropic passthrough interface), standing in for
// bedrock/vertex/foundry in the H2 guard.
type mockMessagesProvider struct {
    mockProvider
    response *AnthropicResponse
    events []AnthropicStreamEvent
    messagesErr error
}

func (m *mockMessagesProvider) Messages(ctx context.Context, req *AnthropicRequest) (*AnthropicResponse, error) {
    if m.messagesErr != nil {
        return nil, m.messagesErr
    }
    if m.response != nil {
        return m.response, nil
    }
    return &AnthropicResponse{}, nil
}
func (m *mockMessagesProvider) StreamMessages(ctx context.Context, req *AnthropicRequest) (<-chan AnthropicStreamEvent, error) {
    if m.streamErr != nil {
        return nil, m.streamErr
    }
    ch := make(chan AnthropicStreamEvent, len(m.events))
    for _, event := range m.events {
        ch <- event
    }
    close(ch)
    return ch, nil
}

func Test857_NativeMessagesRouteHealth(t *testing.T) {
    for _, tc := range []struct {
        name string
        events []AnthropicStreamEvent
        response *AnthropicResponse
        streamErr error
        want bool
    }{
        {name: "finished text", events: []AnthropicStreamEvent{
            {Type: "content_block_delta", Delta: []byte(`{"type":"text_delta","text":"ok"}`)},
            {Type: "message_delta", Delta: []byte(`{"stop_reason":"end_turn"}`)},
            {Type: "message_stop"},
        }, want: true},
        {name: "tool use", events: []AnthropicStreamEvent{
            {Type: "content_block_start", ContentBlock: &AnthropicContentBlock{Type: "tool_use", ID: "call-1", Name: "lookup"}},
            {Type: "message_delta", Delta: []byte(`{"stop_reason":"tool_use"}`)},
            {Type: "message_stop"},
        }, want: true},
        {name: "truncated text", events: []AnthropicStreamEvent{
            {Type: "content_block_delta", Delta: []byte(`{"type":"text_delta","text":"partial"}`)},
            {Type: "message_delta", Delta: []byte(`{"stop_reason":"max_tokens"}`)},
            {Type: "message_stop"},
        }, want: false},
        {name: "empty response", events: []AnthropicStreamEvent{
            {Type: "message_delta", Delta: []byte(`{"stop_reason":"end_turn"}`)},
            {Type: "message_stop"},
        }, want: false},
        {name: "missing terminal", events: []AnthropicStreamEvent{
            {Type: "content_block_delta", Delta: []byte(`{"type":"text_delta","text":"partial"}`)},
        }, want: false},
        {name: "error after terminal", events: []AnthropicStreamEvent{
            {Type: "content_block_delta", Delta: []byte(`{"type":"text_delta","text":"ok"}`)},
            {Type: "message_delta", Delta: []byte(`{"stop_reason":"end_turn"}`)},
            {Type: "message_stop"},
            {Type: "error"},
        }, want: false},
        {name: "setup error", streamErr: errors.New("503"), want: false},
        {name: "nonstream response", response: &AnthropicResponse{
            Content: []AnthropicContentBlock{{Type: "text", Text: "ok"}}, StopReason: "end_turn",
        }, want: true},
        {name: "nonstream tool use", response: &AnthropicResponse{
            Content: []AnthropicContentBlock{{Type: "tool_use", ID: "call-1", Name: "lookup"}}, StopReason: "tool_use",
        }, want: true},
        {name: "nonstream stop reason rejected", response: &AnthropicResponse{
            Content: []AnthropicContentBlock{{Type: "text", Text: "ok"}}, StopReason: "stop",
        }, want: false},
        {name: "nonstream tool calls reason rejected", response: &AnthropicResponse{
            Content: []AnthropicContentBlock{{Type: "tool_use", ID: "call-1"}}, StopReason: "tool_calls",
        }, want: false},
        {name: "stream stop reason rejected", events: []AnthropicStreamEvent{
            {Type: "content_block_delta", Delta: []byte(`{"type":"text_delta","text":"ok"}`)},
            {Type: "message_delta", StopReason: "stop"},
            {Type: "message_stop"},
        }, want: false},
        {name: "stream tool calls reason rejected", events: []AnthropicStreamEvent{
            {Type: "content_block_delta", Delta: []byte(`{"type":"text_delta","text":"ok"}`)},
            {Type: "message_delta", StopReason: "tool_calls"},
            {Type: "message_stop"},
        }, want: false},
        {name: "malformed message delta", events: []AnthropicStreamEvent{
            {Type: "content_block_delta", Delta: []byte(`{"type":"text_delta","text":"ok"}`)},
            {Type: "message_delta", Delta: []byte(`{"stop_reason":`)},
            {Type: "message_stop"},
        }, want: false},
        {name: "empty nonstream response", response: &AnthropicResponse{StopReason: "end_turn"}, want: false},
    } {
        t.Run(tc.name, func(t *testing.T) {
            rec := &outcomeRecorder{}
            SetCloudOutcomeRecorder(rec)
            t.Cleanup(func() { SetCloudOutcomeRecorder(nil) })
            provider := &mockMessagesProvider{mockProvider: mockProvider{name: "native-cloud", streamErr: tc.streamErr}, events: tc.events, response: tc.response}
            wrapped, ok := WrapCloudTracking(provider).(MessagesProvider)
            if !ok {
                t.Fatal("wrapped native provider does not preserve MessagesProvider")
            }
            req := &AnthropicRequest{Model: "upstream-v2", RouteHealthModel: "flash"}
            if tc.response != nil {
                _, err := wrapped.Messages(context.Background(), req)
                if err != nil {
                    t.Fatal(err)
                }
            } else {
                stream, err := wrapped.StreamMessages(context.Background(), req)
                if tc.streamErr != nil {
                    if err == nil {
                        t.Fatal("expected setup error")
                    }
                } else {
                    if err != nil {
                        t.Fatal(err)
                    }
                    for range stream {
                    }
                }
            }
            rec.mu.Lock()
            defer rec.mu.Unlock()
            if len(rec.routeOutcomes) != 1 || rec.routeOutcomes[0].ok != tc.want || rec.routeOutcomes[0].backend != "native-cloud" || rec.routeOutcomes[0].model != "flash" {
                t.Fatalf("route health = %+v, want backend=native-cloud model=flash ok=%v", rec.routeOutcomes, tc.want)
            }
        })
    }
}

func Test857_NativeCanceledResponseIsNotRouteHealth(t *testing.T) {
    rec := &outcomeRecorder{}
    SetCloudOutcomeRecorder(rec)
    t.Cleanup(func() { SetCloudOutcomeRecorder(nil) })
    provider := &mockMessagesProvider{mockProvider: mockProvider{name: "native-cloud"}, response: &AnthropicResponse{
        Content: []AnthropicContentBlock{{Type: "text", Text: "ok"}}, StopReason: "end_turn",
    }}
    wrapped := WrapCloudTracking(provider).(MessagesProvider)
    ctx, cancel := context.WithCancel(context.Background())
    cancel()
    _, err := wrapped.Messages(ctx, &AnthropicRequest{Model: "flash"})
    if err != nil {
        t.Fatal(err)
    }
    if len(rec.routeOutcomes) != 1 || rec.routeOutcomes[0].ok {
        t.Fatalf("canceled native response recorded healthy route: %+v", rec.routeOutcomes)
    }
}

type failingAfterDataReader struct {
    data string
    delivered bool
}

func (r *failingAfterDataReader) Read(buffer []byte) (int, error) {
    if !r.delivered {
        r.delivered = true
        return copy(buffer, r.data), nil
    }
    return 0, errors.New("upstream connection reset")
}

func Test857_AnthropicParserFailureIsVisibleToHealthTracking(t *testing.T) {
    for _, tc := range []struct {
        name string
        body io.Reader
    }{
        {name: "malformed sse after valid terminal", body: strings.NewReader("data: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"ok\"}}\n\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"}}\n\ndata: {\"type\":\"message_stop\"}\n\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\n\n")},
        {name: "read error after terminal", body: &failingAfterDataReader{data: "data: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"ok\"}}\n\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"}}\n\ndata: {\"type\":\"message_stop\"}\n\n"}},
    } {
        t.Run(tc.name, func(t *testing.T) {
            rec := &outcomeRecorder{}
            SetCloudOutcomeRecorder(rec)
            t.Cleanup(func() { SetCloudOutcomeRecorder(nil) })
            input := make(chan AnthropicStreamEvent)
            go func() {
                defer close(input)
                parseAnthropicStreamEvents(context.Background(), tc.body, input)
            }()
            wrapped := wrapNativeRouteHealth(context.Background(), input, "native-cloud", "flash")
            for range wrapped {
            }
            if len(rec.routeOutcomes) != 1 || rec.routeOutcomes[0].ok {
                t.Fatalf("parser failure recorded healthy route: %+v", rec.routeOutcomes)
            }
        })
    }
}

// TestH2_WrappedMessagesProvider_Unwraps guards audit H2: a cloud provider
// implementing MessagesProvider, when wrapped by WrapCloudTracking, must STILL
// be resolvable as a MessagesProvider via the Unwrap chain. Before the fix,
// cloudTrackingProvider did not expose Unwrap and did not redeclare
// MessagesProvider, so the /v1/messages handler's type assertion failed and
// silently routed Claude requests through the lossy OpenAI conversion path
// (dropping tool_use/thinking SSE events). Revert Unwrap() → this assertion
// fails.
func TestH2_WrappedMessagesProvider_Unwraps(t *testing.T) {
    signed := &mockMessagesProvider{mockProvider: mockProvider{name: "bedrock"}}
    wrapped := WrapCloudTracking(signed)

    // Native MessagesProvider methods now pass through directly so the wrapper
    // can record route health; the server still resolves through the same interface.
    if _, ok := wrapped.(MessagesProvider); !ok {
        t.Fatalf("H2: cloudTrackingProvider must preserve native MessagesProvider methods")
    }

    // It must expose Unwrap, and the unwrapped provider must satisfy
    // MessagesProvider — this is what the /v1/messages handler relies on.
    unwrapper, ok := wrapped.(interface{ Unwrap() Provider })
    if !ok {
        t.Fatalf("H2: cloudTrackingProvider must expose Unwrap() so MessagesProvider resolves through the decorator chain")
    }
    inner := unwrapper.Unwrap()
    if inner == nil {
        t.Fatalf("H2: Unwrap() returned nil")
    }
    if _, ok := inner.(MessagesProvider); !ok {
        t.Fatalf("H2: unwrapped provider must satisfy MessagesProvider (bedrock/vertex/foundry native Anthropic passthrough), got %T", inner)
    }
}

// --- G1: outcome recording for per-deployment cooldown (#551) ---

type outcomeRecorder struct {
    mu     sync.Mutex
    events []outcomeEvent
    routeOutcomes []routeOutcomeEvent
}

type routeOutcomeEvent struct {
    backend string
    model string
    ok bool
}

func (r *outcomeRecorder) RecordRouteOutcome(backend, model string, ok bool) {
    r.mu.Lock()
    r.routeOutcomes = append(r.routeOutcomes, routeOutcomeEvent{backend: backend, model: model, ok: ok})
    r.mu.Unlock()
}

type outcomeEvent struct {
    backend string
    ok      bool
}

func (r *outcomeRecorder) RecordOutcome(backend string, ok bool) {
    r.mu.Lock()
    r.events = append(r.events, outcomeEvent{backend, ok})
    r.mu.Unlock()
}

type stubProvider struct {
    name      string
    chatErr   error
    streamErr error
    embedErr  error
}

func (s *stubProvider) Name() string                         { return s.name }
func (s *stubProvider) HealthCheck(ctx context.Context) error { return nil }
func (s *stubProvider) ListModels(ctx context.Context) ([]ModelInfo, error) {
    return nil, nil
}
func (s *stubProvider) Chat(ctx context.Context, req *ChatRequest) (*ChatResponse, error) {
    if s.chatErr != nil {
        return nil, s.chatErr
    }
    return &ChatResponse{}, nil
}
func (s *stubProvider) StreamChat(ctx context.Context, req *ChatRequest) (<-chan StreamChunk, error) {
    if s.streamErr != nil {
        return nil, s.streamErr
    }
    ch := make(chan StreamChunk, 1)
    close(ch)
    return ch, nil
}
func (s *stubProvider) Embedding(ctx context.Context, req *EmbeddingRequest) (*EmbeddingResponse, error) {
    if s.embedErr != nil {
        return nil, s.embedErr
    }
    return &EmbeddingResponse{}, nil
}
func (s *stubProvider) Rerank(ctx context.Context, req *RerankRequest) (*RerankResponse, error) {
    return &RerankResponse{}, nil
}

func TestCloudTrackingOutcomeRecorded(t *testing.T) {
    rec := &outcomeRecorder{}
    prev := cloudOutcomeRecorder
    SetCloudOutcomeRecorder(rec)
    defer SetCloudOutcomeRecorder(prev)

    ok := &stubProvider{name: "good-cloud"}
    bad := &stubProvider{name: "bad-cloud", chatErr: errors.New("503"), streamErr: errors.New("dial fail"), embedErr: errors.New("timeout")}

    ctx := context.Background()
    _, _ = WrapCloudTracking(ok).Chat(ctx, &ChatRequest{})
    _, _ = WrapCloudTracking(bad).Chat(ctx, &ChatRequest{})
    _, _ = WrapCloudTracking(bad).StreamChat(ctx, &ChatRequest{})
    _, _ = WrapCloudTracking(ok).StreamChat(ctx, &ChatRequest{})
    _, _ = WrapCloudTracking(bad).Embedding(ctx, &EmbeddingRequest{})
    _, _ = WrapCloudTracking(ok).Embedding(ctx, &EmbeddingRequest{})

    rec.mu.Lock()
    events := append([]outcomeEvent(nil), rec.events...)
    rec.mu.Unlock()

    want := []outcomeEvent{
        {"good-cloud", true},
        {"bad-cloud", false},
        {"bad-cloud", false},
        {"good-cloud", true},
        {"bad-cloud", false},
        {"good-cloud", true},
    }
    if len(events) != len(want) {
        t.Fatalf("expected %d outcome events, got %d: %+v", len(want), len(events), events)
    }
    for i, w := range want {
        if events[i] != w {
            t.Fatalf("event %d: expected %+v, got %+v", i, w, events[i])
        }
    }
}

func TestCloudTrackingOutcomeNilRecorderSafe(t *testing.T) {
    prev := cloudOutcomeRecorder
    SetCloudOutcomeRecorder(nil)
    defer SetCloudOutcomeRecorder(prev)

    p := WrapCloudTracking(&stubProvider{name: "any-cloud", chatErr: errors.New("boom")})
    if _, err := p.Chat(context.Background(), &ChatRequest{}); err == nil {
        t.Fatal("expected error passthrough")
    }
}
