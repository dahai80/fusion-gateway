package server

// #957 tests: Responses API request conversion, non-stream translation,
// stream translation, and end-to-end inheritance of the chat pipeline.

import (
    "encoding/json"
    "net/http"
    "net/http/httptest"
    "strings"
    "testing"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/adapter"
    "github.com/fusion-gateway/fusion-gateway/internal/config"
)

func Test957_ConvertStringInputAndInstructions(t *testing.T) {
    mt := 64
    temp := 0.2
    rr := &ResponsesRequest{
        Model: "glm-4.7-flash", Instructions: "be terse",
        Input: json.RawMessage(`"hello"`),
        MaxOutputTokens: &mt, Temperature: &temp,
    }
    chat, convErr := responsesToChatRequest(rr)
    if convErr != "" {
        t.Fatalf("conversion failed: %s", convErr)
    }
    if len(chat.Messages) != 2 {
        t.Fatalf("expected system+user messages, got %d", len(chat.Messages))
    }
    if chat.Messages[0].Role != "system" || chat.Messages[0].Content != "be terse" {
        t.Fatalf("instructions must map to a system message, got %+v", chat.Messages[0])
    }
    if chat.Messages[1].Role != "user" || chat.Messages[1].Content != "hello" {
        t.Fatalf("string input must map to a user message, got %+v", chat.Messages[1])
    }
    if chat.MaxTokens == nil || *chat.MaxTokens != 64 {
        t.Fatalf("max_output_tokens must map to max_tokens, got %+v", chat.MaxTokens)
    }
}

func Test957_ConvertToolItems(t *testing.T) {
    rr := &ResponsesRequest{
        Model: "glm-4.7-flash",
        Input: json.RawMessage(`[
            {"type":"message","role":"user","content":"weather?"},
            {"type":"function_call","call_id":"call_1","name":"get_weather","arguments":"{\"city\":\"sf\"}"},
            {"type":"function_call_output","call_id":"call_1","output":"sunny"}
        ]`),
        Tools: []ResponsesFunctionTool{{
            Type: "function", Name: "get_weather", Description: "w", Parameters: json.RawMessage(`{"type":"object"}`),
        }},
        ToolChoice: json.RawMessage(`"auto"`),
    }
    chat, convErr := responsesToChatRequest(rr)
    if convErr != "" {
        t.Fatalf("conversion failed: %s", convErr)
    }
    if len(chat.Messages) != 3 {
        t.Fatalf("expected 3 messages, got %d: %+v", len(chat.Messages), chat.Messages)
    }
    if chat.Messages[1].ToolCalls == nil {
        t.Fatalf("function_call item must map to assistant tool_calls")
    }
    if chat.Messages[2].Role != "tool" || chat.Messages[2].ToolCallID != "call_1" {
        t.Fatalf("function_call_output must map to a tool message, got %+v", chat.Messages[2])
    }
    tools, ok := chat.Tools.([]responsesChatTool)
    if !ok || len(tools) != 1 || tools[0].Function.Name != "get_weather" {
        t.Fatalf("tools must map to chat function-tool shape, got %+v", chat.Tools)
    }
}

func Test957_UnknownToolTypesIgnored(t *testing.T) {
    rr := &ResponsesRequest{
        Model: "glm-4.7-flash", Input: json.RawMessage(`"hi"`),
        Tools: []ResponsesFunctionTool{
            {Type: "web_search"},
            {Type: "function", Name: "get_weather"},
        },
    }
    chat, convErr := responsesToChatRequest(rr)
    if convErr != "" {
        t.Fatalf("server-side tool types must be dropped, not rejected: %s", convErr)
    }
    tools := chat.Tools.([]responsesChatTool)
    if len(tools) != 1 || tools[0].Function.Name != "get_weather" {
        t.Fatalf("only the function tool must survive, got %+v", tools)
    }
}

func Test957_NamespaceToolsFlattened(t *testing.T) {
    rr := &ResponsesRequest{
        Model: "glm-4.7-flash", Input: json.RawMessage(`"hi"`),
        Tools: []ResponsesFunctionTool{{
            Type: "namespace", Name: "goals", Description: "g",
            Tools: []ResponsesFunctionTool{
                {Type: "function", Name: "create_goal", Description: "c", Parameters: json.RawMessage(`{"type":"object"}`)},
                {Type: "web_search"},
            },
        }},
    }
    chat, convErr := responsesToChatRequest(rr)
    if convErr != "" {
        t.Fatalf("namespace flatten failed: %s", convErr)
    }
    tools := chat.Tools.([]responsesChatTool)
    if len(tools) != 1 || tools[0].Function.Name != "goals.create_goal" {
        t.Fatalf("namespace must flatten to dotted function name, got %+v", tools)
    }
}

func Test957_PreviousResponseIDRejected(t *testing.T) {
    s := responsesTestServer(t)
    body := `{"model":"glm-4.7-flash","input":"hi","previous_response_id":"resp_old"}`
    rec := runResponses(s, body)
    if rec.Code != http.StatusBadRequest {
        t.Fatalf("previous_response_id must be a clear 400, got %d body=%s", rec.Code, rec.Body.String())
    }
}

func Test957_NonStreamTranslation(t *testing.T) {
    chatBody := map[string]interface{}{
        "id": "cmpl-x", "object": "chat.completion", "created": time.Now().Unix(), "model": "glm-4.7-flash",
        "choices": []map[string]interface{}{{
            "index": 0,
            "message": map[string]interface{}{"role": "assistant", "content": "pong"},
            "finish_reason": "stop",
        }},
        "usage": map[string]interface{}{"prompt_tokens": 5, "completion_tokens": 7, "total_tokens": 12},
    }
    raw, _ := json.Marshal(chatBody)
    out, err := translateChatResponseJSON(raw)
    if err != nil {
        t.Fatalf("translate: %v", err)
    }
    var env responsesEnvelope
    if err := json.Unmarshal(out, &env); err != nil {
        t.Fatalf("envelope decode: %v body=%s", err, out)
    }
    if env.Object != "response" || env.Status != "completed" {
        t.Fatalf("bad envelope header: %+v", env)
    }
    if env.Usage == nil || env.Usage.InputTokens != 5 || env.Usage.OutputTokens != 7 || env.Usage.TotalTokens != 12 {
        t.Fatalf("usage must map input/output/total, got %+v", env.Usage)
    }
    if len(env.Output) != 1 || env.Output[0].Type != "message" ||
        env.Output[0].Content[0].Type != "output_text" || env.Output[0].Content[0].Text != "pong" {
        t.Fatalf("message output must carry output_text, got %+v", env.Output)
    }
}

func Test957_NonStreamEndToEnd(t *testing.T) {
    s := responsesTestServer(t)
    body := `{"model":"glm-4.7-flash","input":"ping","store":false}`
    rec := runResponses(s, body)
    if rec.Code != http.StatusOK {
        t.Fatalf("expected 200, got %d body=%s", rec.Code, rec.Body.String())
    }
    var env responsesEnvelope
    if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
        t.Fatalf("response is not a Responses envelope: %v body=%s", err, rec.Body.String())
    }
    if env.Status != "completed" || env.Object != "response" {
        t.Fatalf("bad envelope: %+v", env)
    }
    if len(env.Output) == 0 || env.Output[0].Content[0].Text != "responses-ok" {
        t.Fatalf("text must round-trip, got %+v", env.Output)
    }
    if env.Usage == nil || env.Usage.OutputTokens != 3 {
        t.Fatalf("usage must be present, got %+v", env.Usage)
    }
}

func Test957_StreamEndToEnd(t *testing.T) {
    s := responsesTestServerStream(t)
    body := `{"model":"glm-4.7-flash","input":"ping","stream":true}`
    rec := runResponses(s, body)
    if rec.Code != http.StatusOK {
        t.Fatalf("expected 200, got %d body=%s", rec.Code, rec.Body.String())
    }
    raw := rec.Body.String()
    for _, want := range []string{
        "event: response.created",
        "event: response.output_item.added",
        "event: response.output_text.delta",
        `"delta":"hel"`, `"delta":"lo"`,
        "event: response.output_text.done",
        "event: response.output_item.done",
        "event: response.completed",
    } {
        if !strings.Contains(raw, want) {
            t.Fatalf("stream missing %q\nraw:\n%s", want, raw)
        }
    }
    // completed carries usage + assembled output
    completedIdx := strings.Index(raw, "event: response.completed")
    tail := raw[completedIdx:]
    if !strings.Contains(tail, `"input_tokens":2`) || !strings.Contains(tail, `"output_tokens":5`) {
        t.Fatalf("response.completed must carry usage, tail=%s", tail)
    }
    if !strings.Contains(tail, `"text":"hello"`) {
        t.Fatalf("completed output must assemble full text, tail=%s", tail)
    }
}

func Test957_StreamToolCallEvents(t *testing.T) {
    s := responsesTestServerStreamTools(t)
    body := `{"model":"glm-4.7-flash","input":"weather?","stream":true,"tools":[{"type":"function","name":"get_weather"}]}`
    rec := runResponses(s, body)
    if rec.Code != http.StatusOK {
        t.Fatalf("expected 200, got %d body=%s", rec.Code, rec.Body.String())
    }
    raw := rec.Body.String()
    for _, want := range []string{
        "event: response.output_item.added",
        `"type":"function_call"`,
        "event: response.function_call_arguments.delta",
        "event: response.function_call_arguments.done",
        `"name":"get_weather"`,
        "event: response.completed",
    } {
        if !strings.Contains(raw, want) {
            t.Fatalf("tool stream missing %q\nraw:\n%s", want, raw)
        }
    }
}

func Test957_ErrorPassthroughNon200(t *testing.T) {
    s := responsesTestServer(t)
    body := `{"model":"role:does-not-exist","input":"hi"}`
    rec := runResponses(s, body)
    if rec.Code == http.StatusOK {
        t.Fatalf("blocked model must fail, got 200 body=%s", rec.Body.String())
    }
    if !strings.Contains(rec.Body.String(), "error") {
        t.Fatalf("error body must pass through, got %s", rec.Body.String())
    }
}

// --- helpers ---

func responsesTestServer(t *testing.T) *Server {
    t.Helper()
    s := newTestServerR2()
    provider := &mockProvider{
        name: "fusion-mlx", healthy: true,
        chatResp: &adapter.ChatResponse{
            ID: "cmpl-957", Object: "chat.completion", Created: time.Now().Unix(), Model: "glm-4.7-flash",
            Choices: []adapter.ChatChoice{{Index: 0,
                Message: map[string]interface{}{"role": "assistant", "content": "responses-ok"},
                FinishReason: "stop"}},
            Usage: adapter.UsageResponse{PromptTokens: 2, CompletionTokens: 3, TotalTokens: 5},
        },
    }
    s.pool.Register("fusion-mlx", provider, config.BackendConfig{Type: "fusion-mlx", Enabled: true, BaseURL: "http://localhost:0"})
    s.cfg.Config.Routing.Fallback.CloudDefault = "fusion-mlx"
    return s
}

func streamChunkChunks() []adapter.StreamChunk {
    mk := func(delta map[string]interface{}) adapter.StreamChunk {
        return adapter.StreamChunk{ID: "cmpl-s", Object: "chat.completion.chunk", Created: time.Now().Unix(),
            Model: "glm-4.7-flash", Choices: []adapter.ChoiceDelta{{Index: 0, Delta: delta}}}
    }
    finish := mk(map[string]interface{}{})
    fr := "stop"
    finish.Choices[0].FinishReason = &fr
    usage := adapter.StreamChunk{
        ID: "cmpl-s", Object: "chat.completion.chunk", Created: time.Now().Unix(), Model: "glm-4.7-flash",
        Usage: &adapter.UsageResponse{PromptTokens: 2, CompletionTokens: 5, TotalTokens: 7},
        // Raw carries the usage-only frame — observe() requires verbatim
        // upstream bytes to accept a usage-only candidate (#853 contract).
        Raw: []byte(`{"id":"cmpl-s","object":"chat.completion.chunk","created":0,"model":"glm-4.7-flash","choices":[],"usage":{"prompt_tokens":2,"completion_tokens":5,"total_tokens":7}}`),
    }
    return []adapter.StreamChunk{
        mk(map[string]interface{}{"role": "assistant"}),
        mk(map[string]interface{}{"content": "hel"}),
        mk(map[string]interface{}{"content": "lo"}),
        finish,
        usage,
        {Raw: []byte("[DONE]")},
    }
}

func responsesTestServerStream(t *testing.T) *Server {
    t.Helper()
    s := newTestServerR2()
    ch := make(chan adapter.StreamChunk, 16)
    for _, c := range streamChunkChunks() {
        ch <- c
    }
    close(ch)
    provider := &mockProvider{name: "fusion-mlx", healthy: true, streamCh: ch}
    s.pool.Register("fusion-mlx", provider, config.BackendConfig{Type: "fusion-mlx", Enabled: true, BaseURL: "http://localhost:0"})
    s.cfg.Config.Routing.Fallback.CloudDefault = "fusion-mlx"
    return s
}

func responsesTestServerStreamTools(t *testing.T) *Server {
    t.Helper()
    s := newTestServerR2()
    mk := func(delta map[string]interface{}) adapter.StreamChunk {
        return adapter.StreamChunk{ID: "cmpl-t", Object: "chat.completion.chunk", Created: time.Now().Unix(),
            Model: "glm-4.7-flash", Choices: []adapter.ChoiceDelta{{Index: 0, Delta: delta}}}
    }
    finish := mk(map[string]interface{}{})
    fr := "tool_calls"
    finish.Choices[0].FinishReason = &fr
    ch := make(chan adapter.StreamChunk, 8)
    ch <- mk(map[string]interface{}{"role": "assistant", "tool_calls": []map[string]interface{}{{
        "index": 0, "id": "call_9", "type": "function",
        "function": map[string]interface{}{"name": "get_weather", "arguments": ""},
    }}})
    ch <- mk(map[string]interface{}{"tool_calls": []map[string]interface{}{{
        "index": 0, "function": map[string]interface{}{"arguments": "{\"city\":\"sf\"}"},
    }}})
    ch <- finish
    ch <- adapter.StreamChunk{Raw: []byte("[DONE]")}
    close(ch)
    provider := &mockProvider{name: "fusion-mlx", healthy: true, streamCh: ch}
    s.pool.Register("fusion-mlx", provider, config.BackendConfig{Type: "fusion-mlx", Enabled: true, BaseURL: "http://localhost:0"})
    s.cfg.Config.Routing.Fallback.CloudDefault = "fusion-mlx"
    return s
}

func runResponses(s *Server, body string) *httptest.ResponseRecorder {
    rec := httptest.NewRecorder()
    req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
    req = req.WithContext(config.WithSnapshot(req.Context(), s.cfg))
    s.handleResponses(rec, req)
    return rec
}
