package adapter

import (
    "context"
    "net/http"
    "net/http/httptest"
    "testing"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
)

// #956: the Anthropic→OpenAI stream conversion built the terminal
// message_delta chunk with PromptTokens: 0 and TotalTokens = outputTokens,
// dropping the upstream's authoritative input_tokens (message_start usage).
// Clients that asked for stream_options.include_usage received a usage frame
// with a zero prompt — or nothing at all once the gateway stripped the
// inline usage from the choices-bearing chunk.

var sse956 = [][]byte{
    []byte(`{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"glm-5","usage":{"input_tokens":10,"output_tokens":0}}}`),
    []byte(`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`),
    []byte(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}`),
    []byte(`{"type":"content_block_stop","index":0}`),
    []byte(`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":49}}`),
    []byte(`{"type":"message_stop"}`),
}

func Test956_AnthropicStreamFinishChunkCarriesFullUsage(t *testing.T) {
    srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        writeAnthropicSSE(w, sse956)
    }))
    t.Cleanup(srv.Close)
    p := NewAnthropicProvider("anthropic", config.BackendConfig{BaseURL: srv.URL, APIKey: "test-key"})
    ch, err := p.StreamChat(context.Background(), &ChatRequest{
        Model:    "glm-5",
        Messages: []ChatMessage{{Role: "user", Content: "hi"}},
    })
    if err != nil {
        t.Fatalf("StreamChat: %v", err)
    }
    var finish *StreamChunk
    for chunk := range ch {
        for _, c := range chunk.Choices {
            if c.FinishReason != nil && *c.FinishReason != "" {
                copy := chunk
                finish = &copy
            }
        }
    }
    if finish == nil {
        t.Fatal("no finish chunk in converted stream")
    }
    if finish.Usage == nil {
        t.Fatal("finish chunk carries no usage")
    }
    if finish.Usage.PromptTokens != 10 {
        t.Errorf("PromptTokens = %d, want 10 (message_start input_tokens)", finish.Usage.PromptTokens)
    }
    if finish.Usage.CompletionTokens != 49 {
        t.Errorf("CompletionTokens = %d, want 49 (message_delta output_tokens)", finish.Usage.CompletionTokens)
    }
    if finish.Usage.TotalTokens != 59 {
        t.Errorf("TotalTokens = %d, want 59 (prompt + completion)", finish.Usage.TotalTokens)
    }
}
