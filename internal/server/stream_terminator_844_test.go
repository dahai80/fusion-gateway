package server

// #844 tests: exact-usage stream terminator — emitted on every clean
// stream end (not only include_usage callers), carrying prompt/cached/
// completion tokens; kill switch routing.stream.terminator_usage=false
// restores include_usage-only semantics.

import (
    "encoding/json"
    "fmt"
    "net/http"
    "net/http/httptest"
    "strings"
    "testing"

    "github.com/fusion-gateway/fusion-gateway/internal/adapter"
    "github.com/fusion-gateway/fusion-gateway/internal/config"
)

func sse844Frames(t *testing.T, body string) []map[string]any {
    t.Helper()
    var frames []map[string]any
    for _, line := range strings.Split(body, "\n") {
        line = strings.TrimSpace(line)
        if !strings.HasPrefix(line, "data: ") || line == "data: [DONE]" {
            continue
        }
        var m map[string]any
        if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &m); err != nil {
            t.Fatalf("non-JSON SSE frame: %q", line)
        }
        frames = append(frames, m)
    }
    return frames
}

func runStream844(t *testing.T, killSwitch bool, includeUsage bool, sendUsageChunk bool) (*httptest.ResponseRecorder, []map[string]any) {
    t.Helper()
    s := newTestServerR2()
    t.Cleanup(func() { s.cache.Close() })
    if killSwitch {
        off := false
        s.cfg.Config.Routing.Stream.TerminatorUsage = &off
    }
    ch := make(chan adapter.StreamChunk, 8)
    ch <- adapter.StreamChunk{ID: "c844", Model: "qwen2.5-7b", Created: 1700000000, Choices: []adapter.ChoiceDelta{{Delta: map[string]interface{}{"content": "hello"}}}}
    ch <- adapter.StreamChunk{ID: "c844", Model: "qwen2.5-7b", Created: 1700000000, Choices: []adapter.ChoiceDelta{{Delta: map[string]interface{}{}, FinishReason: strPtr("stop")}}}
    if sendUsageChunk {
        ch <- adapter.StreamChunk{ID: "c844", Model: "qwen2.5-7b", Created: 1700000000, Choices: []adapter.ChoiceDelta{}, Usage: &adapter.UsageResponse{PromptTokens: 10, CompletionTokens: 4}}
    }
    close(ch)
    s.pool.Register("fusion-mlx", &mockProvider{name: "fusion-mlx", healthy: true, streamCh: ch},
        config.BackendConfig{Type: "fusion-mlx", Enabled: true, BaseURL: "http://localhost:0"})
    s.cfg.Config.Routing.Fallback.CloudDefault = "fusion-mlx"

    body := `{"model":"qwen2.5-7b","stream":true,"messages":[{"role":"user","content":"hi"}],"stream_options":{"include_usage":` + map[bool]string{true: "true", false: "false"}[includeUsage] + `}}`
    rec := httptest.NewRecorder()
    req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
    req = req.WithContext(config.WithSnapshot(req.Context(), s.cfg))
    s.handleChatCompletions(rec, req)
    if rec.Code != 200 {
        t.Fatalf("status %d body=%s", rec.Code, rec.Body.String())
    }
    return rec, sse844Frames(t, rec.Body.String())
}

func Test844_TerminatorAlwaysEmitted(t *testing.T) {
    rec, frames := runStream844(t, false, false, true)
    if len(frames) == 0 {
        t.Fatalf("no SSE frames, body=%s", rec.Body.String())
    }
    last := frames[len(frames)-1]
    u, ok := last["usage"].(map[string]any)
    if !ok {
        t.Fatalf("terminator usage frame missing, got %v", last)
    }
    if u["prompt_tokens"].(float64) <= 0 {
        t.Fatalf("prompt_tokens must be positive, got %v", u["prompt_tokens"])
    }
    if u["completion_tokens"].(float64) != 4 {
        t.Fatalf("completion_tokens must match upstream-reported count, got %v", u["completion_tokens"])
    }
    d, ok := u["prompt_tokens_details"].(map[string]any)
    if !ok {
        t.Fatalf("prompt_tokens_details missing: %v", u)
    }
    if _, present := d["cached_tokens"]; !present {
        t.Fatal("cached_tokens field missing from prompt_tokens_details")
    }
    if !strings.Contains(rec.Body.String(), "data: [DONE]") {
        t.Fatal("[DONE] must follow the terminator")
    }
}

func Test844_TerminatorCachedTokensCaptured(t *testing.T) {
    s := newTestServerR2()
    t.Cleanup(func() { s.cache.Close() })
    ch := make(chan adapter.StreamChunk, 8)
    ch <- adapter.StreamChunk{ID: "c844b", Model: "qwen2.5-7b", Created: 1700000000, Choices: []adapter.ChoiceDelta{{Delta: map[string]interface{}{"content": "x"}}}}
    ch <- adapter.StreamChunk{ID: "c844b", Model: "qwen2.5-7b", Created: 1700000000, Choices: []adapter.ChoiceDelta{}, Usage: &adapter.UsageResponse{PromptTokens: 10, CompletionTokens: 2, PromptTokensDetails: &adapter.PromptTokensDetails{CachedTokens: 8}}}
    close(ch)
    s.pool.Register("fusion-mlx", &mockProvider{name: "fusion-mlx", healthy: true, streamCh: ch},
        config.BackendConfig{Type: "fusion-mlx", Enabled: true, BaseURL: "http://localhost:0"})
    s.cfg.Config.Routing.Fallback.CloudDefault = "fusion-mlx"

    rec := httptest.NewRecorder()
    req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"qwen2.5-7b","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
    req = req.WithContext(config.WithSnapshot(req.Context(), s.cfg))
    s.handleChatCompletions(rec, req)
    frames := sse844Frames(t, rec.Body.String())
    last := frames[len(frames)-1]
    u := last["usage"].(map[string]any)
    d := u["prompt_tokens_details"].(map[string]any)
    if d["cached_tokens"].(float64) != 8 {
        t.Fatalf("cached_tokens = %v, want 8", d["cached_tokens"])
    }
}

func Test844_TerminatorKillSwitchOff(t *testing.T) {
    rec, frames := runStream844(t, true, false, false)
    for _, f := range frames {
        if _, has := f["usage"]; has {
            t.Fatalf("kill switch off: usage frame must not be emitted for include_usage=false, body=%s", rec.Body.String())
        }
    }
}

func Test844_IncludeUsageStillWorks(t *testing.T) {
    _, frames := runStream844(t, false, true, false)
    last := frames[len(frames)-1]
    if _, has := last["usage"]; !has {
        t.Fatalf("include_usage caller must still get usage frame")
    }
}

func Test844_TerminatorFrameShape(t *testing.T) {
    _, frames := runStream844(t, false, false, false)
    last := frames[len(frames)-1]
    if last["object"] != "chat.completion.chunk" {
        t.Fatalf("terminator must keep chunk shape, got %v", last["object"])
    }
    choices, _ := last["choices"].([]any)
    if len(choices) != 0 {
        t.Fatalf("terminator choices must be empty, got %v", choices)
    }
    if fmt.Sprint(last["model"]) == "" {
        t.Fatal("terminator must echo model")
    }
}
