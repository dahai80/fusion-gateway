package adapter

import (
    "context"
    "encoding/json"
    "io"
    "net/http"
    "net/http/httptest"
    "strings"
    "testing"
)

// #868: the master /v1/chat/completions proxy validates its body with
// extra="forbid" (contract v1) — unknown top-level fields get a 422, and
// top_p must travel inside extra, not at the top level. The delegation
// provider must shape the request to that contract.
func TestMasterChatProviderChatBodyContract(t *testing.T) {
    var gotPath string
    var gotAuth string
    var gotBody map[string]any
    srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        gotPath = r.URL.Path
        gotAuth = r.Header.Get("Authorization")
        raw, _ := io.ReadAll(r.Body)
        if err := json.Unmarshal(raw, &gotBody); err != nil {
            t.Errorf("master received non-JSON body: %v", err)
        }
        w.Header().Set("Content-Type", "application/json")
        _, _ = w.Write([]byte(`{"id":"cmpl-1","object":"chat.completion","model":"qwen3","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7}}`))
    }))
    defer srv.Close()

    p := NewMasterChatProvider(srv.URL, "shared-secret")
    temp := 0.3
    maxTok := 64
    topP := 0.9
    resp, err := p.Chat(context.Background(), &ChatRequest{
        Model:       "qwen3",
        Messages:    []ChatMessage{{Role: "user", Content: "hello"}},
        Temperature: &temp,
        MaxTokens:   &maxTok,
        TopP:        &topP,
        Stop:        []string{"END"},
        Stream:      false,
    })
    if err != nil {
        t.Fatalf("Chat failed: %v", err)
    }
    if gotPath != "/v1/chat/completions" {
        t.Fatalf("master path = %q, want /v1/chat/completions", gotPath)
    }
    if gotAuth != "Bearer shared-secret" {
        t.Fatalf("authorization = %q, want cluster shared token", gotAuth)
    }
    msg, _ := resp.Choices[0].Message.(map[string]any)
    if msg["content"] != "hi" {
        t.Fatalf("content = %v, want hi", msg["content"])
    }

    if _, ok := gotBody["top_p"]; ok {
        t.Fatal("top_p sent at top level — master contract forbids it (422); must travel in extra")
    }
    extra, ok := gotBody["extra"].(map[string]any)
    if !ok || extra["top_p"] != 0.9 {
        t.Fatalf("extra.top_p = %v, want 0.9", gotBody["extra"])
    }
    if gotBody["model"] != "qwen3" || gotBody["stream"] != false {
        t.Fatalf("model/stream = %v/%v", gotBody["model"], gotBody["stream"])
    }
    if gotBody["temperature"] != 0.3 {
        t.Fatalf("temperature = %v, want 0.3", gotBody["temperature"])
    }
    if gotBody["max_tokens"] != float64(64) {
        t.Fatalf("max_tokens = %v, want 64", gotBody["max_tokens"])
    }
    stop, _ := gotBody["stop"].([]any)
    if len(stop) != 1 || stop[0] != "END" {
        t.Fatalf("stop = %v, want [END]", gotBody["stop"])
    }
}

// Contract-v1 passthrough fields (tools/tool_choice/response_format/grammar/
// adapters/stream_options) forward at the top level when set.
func TestMasterChatProviderChatPassthroughFields(t *testing.T) {
    var gotBody map[string]any
    srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        raw, _ := io.ReadAll(r.Body)
        _ = json.Unmarshal(raw, &gotBody)
        _, _ = w.Write([]byte(`{"id":"c","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
    }))
    defer srv.Close()

    p := NewMasterChatProvider(srv.URL, "")
    _, err := p.Chat(context.Background(), &ChatRequest{
        Model:      "m",
        Messages:   []ChatMessage{{Role: "user", Content: "x"}},
        Tools:      map[string]any{"type": "function"},
        ToolChoice: "auto",
        Grammar:    "bnup-socratic",
        Adapters:   "lora-code",
        ResponseFormat: map[string]any{
            "type": "json_schema",
        },
    })
    if err != nil {
        t.Fatalf("Chat failed: %v", err)
    }
    for _, field := range []string{"tools", "tool_choice", "grammar", "adapters", "response_format"} {
        if _, ok := gotBody[field]; !ok {
            t.Fatalf("contract field %q missing from master body", field)
        }
    }
}

// Master relays the node agent's SSE byte stream verbatim (text/event-stream);
// the provider must parse data: lines (not NDJSON) and preserve the raw frame.
func TestMasterChatProviderStreamChatParsesSSE(t *testing.T) {
    srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        var body map[string]any
        raw, _ := io.ReadAll(r.Body)
        _ = json.Unmarshal(raw, &body)
        if body["stream"] != true {
            t.Errorf("stream flag = %v, want true", body["stream"])
        }
        w.Header().Set("Content-Type", "text/event-stream")
        _, _ = w.Write([]byte("data: {\"id\":\"s1\",\"object\":\"chat.completion.chunk\",\"model\":\"qwen3\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"he\"}}]}\n\n" +
            "data: {\"id\":\"s1\",\"object\":\"chat.completion.chunk\",\"model\":\"qwen3\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"y\"}}]}\n\n" +
            "data: [DONE]\n\n"))
    }))
    defer srv.Close()

    p := NewMasterChatProvider(srv.URL, "")
    ch, err := p.StreamChat(context.Background(), &ChatRequest{
        Model:     "qwen3",
        Messages:  []ChatMessage{{Role: "user", Content: "hi"}},
        MaxTokens: intPtr(16),
        Stream:    true,
    })
    if err != nil {
        t.Fatalf("StreamChat failed: %v", err)
    }

    var content strings.Builder
    frames := 0
    done := false
    for chunk := range ch {
        frames++
        if string(chunk.Raw) == "[DONE]" {
            done = true
            continue
        }
        if chunk.Raw == nil {
            t.Fatalf("frame %d has no Raw passthrough (E1 raw-forward contract broken)", frames)
        }
        if len(chunk.Choices) > 0 {
            if delta, ok := chunk.Choices[0].Delta.(map[string]any); ok {
                if c, ok := delta["content"].(string); ok {
                    content.WriteString(c)
                }
            }
        }
    }
    if content.String() != "hey" {
        t.Fatalf("streamed content = %q, want hey", content.String())
    }
    if !done {
        t.Fatal("[DONE] sentinel missing from stream")
    }
}

// Master errors (quota 429, model unavailable 503, contract 422) surface as
// errors — the provider makes exactly one attempt, no internal replay.
func TestMasterChatProviderSingleAttemptSurfacesError(t *testing.T) {
    hits := 0
    srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        hits++
        http.Error(w, `{"detail":"租户推理并发配额已满, 稍后重试"}`, http.StatusTooManyRequests)
    }))
    defer srv.Close()

    p := NewMasterChatProvider(srv.URL, "")
    _, err := p.Chat(context.Background(), &ChatRequest{
        Model:    "qwen3",
        Messages: []ChatMessage{{Role: "user", Content: "hi"}},
    })
    if err == nil {
        t.Fatal("429 must surface as error, not silent success")
    }
    if hits != 1 {
        t.Fatalf("master hit %d times, want exactly 1 (no replay)", hits)
    }
}

func intPtr(v int) *int { return &v }
