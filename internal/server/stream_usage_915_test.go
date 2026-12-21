package server

import (
    "encoding/json"
    "strings"
    "testing"

    "github.com/fusion-gateway/fusion-gateway/internal/adapter"
)

// 915 helper: MLX attaches the authoritative usage inline on the terminal
// finish chunk (choices + usage in one frame, provenance "final"), never as a
// separate usage-only frame.
func new915FinishChunk(prompt, completion int, cached int) adapter.StreamChunk {
    stop := "stop"
    raw := `{"id":"chatcmpl-915","object":"chat.completion.chunk","created":1700000000,"model":"qwen3.5-4b-4bit-mtp",` +
        `"choices":[{"index":0,"delta":{},"finish_reason":"stop"}],` +
        `"usage":{"prompt_tokens":` + itoa915(prompt) + `,"completion_tokens":` + itoa915(completion) + `,"total_tokens":` + itoa915(prompt+completion) +
        `,"provenance":"final"}}`
    return adapter.StreamChunk{
        ID:     "chatcmpl-915",
        Object: "chat.completion.chunk",
        Model:  "qwen3.5-4b-4bit-mtp",
        Choices: []adapter.ChoiceDelta{
            {Index: 0, FinishReason: &stop},
        },
        Usage: &adapter.UsageResponse{
            PromptTokens:     prompt,
            CompletionTokens: completion,
            TotalTokens:      prompt + completion,
            PromptTokensDetails: &adapter.PromptTokensDetails{
                CachedTokens: cached,
            },
        },
        Raw: json.RawMessage(raw),
    }
}

func itoa915(n int) string {
    b, _ := json.Marshal(n)
    return string(b)
}

// Acceptance 1: inline MLX final usage on a finish chunk becomes exactly one
// authoritative usage-only candidate frame (choices stripped), fail-closed
// semantics preserved.
func Test915_InlineFinalUsageCapturedAsUsageOnlyFrame(t *testing.T) {
    u := &streamTerminalUsage{allowInlineFinal: true}
    content := adapter.StreamChunk{ID: "chatcmpl-915", Choices: []adapter.ChoiceDelta{{Index: 0}}}
    if u.observe(content) {
        t.Fatal("content chunk must be forwarded")
    }
    finish := new915FinishChunk(27, 1, 0)
    if u.observe(finish) {
        t.Fatal("finish chunk must still be forwarded to the client")
    }
    if !u.finished {
        t.Fatal("finish_reason must mark the stream finished")
    }
    frame := u.frame(true)
    if frame == nil {
        t.Fatal("expected authoritative usage-only frame from inline final usage")
    }
    var fields map[string]json.RawMessage
    if err := json.Unmarshal(frame, &fields); err != nil {
        t.Fatalf("frame not valid JSON: %v", err)
    }
    if rawChoices, has := fields["choices"]; has && string(rawChoices) != "[]" {
        t.Fatalf("usage-only frame must carry empty choices, got: %s", rawChoices)
    }
    var usage struct {
        Prompt     int `json:"prompt_tokens"`
        Completion int `json:"completion_tokens"`
        Total      int `json:"total_tokens"`
    }
    if err := json.Unmarshal(fields["usage"], &usage); err != nil {
        t.Fatalf("usage missing: %v", err)
    }
    if usage.Prompt != 27 || usage.Completion != 1 || usage.Total != 28 {
        t.Fatalf("wrong usage numbers: %+v", usage)
    }

}

// Acceptance 4 / fail-closed: without the MLX inline allowance (cloud
// providers), a finish chunk with inline usage is not a candidate — current
// behavior preserved.
func Test915_InlineFinalUsageDisabledOutsideMLX(t *testing.T) {
    u := &streamTerminalUsage{}
    finish := new915FinishChunk(27, 1, 0)
    if u.observe(finish) {
        t.Fatal("finish chunk must still be forwarded")
    }
    if frame := u.frame(true); frame != nil {
        t.Fatalf("cloud inline usage must not become a candidate frame: %s", frame)
    }
}

// Fail-closed: a later usage-only frame that conflicts with the captured
// inline final usage marks the stream ambiguous and suppresses the frame.
func Test915_InlineFinalConflictWithUsageFrameAmbiguous(t *testing.T) {
    u := &streamTerminalUsage{allowInlineFinal: true}
    finish := new915FinishChunk(27, 1, 0)
    u.observe(finish)
    conflict := adapter.StreamChunk{
        Usage: &adapter.UsageResponse{PromptTokens: 30, CompletionTokens: 1, TotalTokens: 31},
        Raw:   json.RawMessage(`{"id":"chatcmpl-915","choices":[],"usage":{"prompt_tokens":30,"completion_tokens":1,"total_tokens":31}}`),
    }
    u.observe(conflict)
    if !u.ambiguous {
        t.Fatal("conflicting usage frame must mark the stream ambiguous")
    }
    if frame := u.frame(true); frame != nil {
        t.Fatalf("ambiguous stream must not emit a usage frame: %s", frame)
    }
}

// Fail-closed: inline final usage with incomplete numbers is rejected.
func Test915_InlineFinalIncompleteUsageRejected(t *testing.T) {
    u := &streamTerminalUsage{allowInlineFinal: true}
    raw := `{"id":"chatcmpl-915","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],` +
        `"usage":{"prompt_tokens":27,"total_tokens":27}}`
    stop := "stop"
    u.observe(adapter.StreamChunk{
        Choices: []adapter.ChoiceDelta{{Index: 0, FinishReason: &stop}},
        Usage:   &adapter.UsageResponse{PromptTokens: 27, TotalTokens: 27},
        Raw:     json.RawMessage(raw),
    })
    if frame := u.frame(true); frame != nil {
        t.Fatalf("incomplete inline usage must not produce a frame: %s", frame)
    }
    if !u.ambiguous {
        t.Fatal("incomplete inline usage must mark the stream ambiguous")
    }
}

// Acceptance 3 (unit half): a clean inline capture is not poisoned by a
// trailing identical usage-only frame (some MLX versions emit both).
func Test915_InlineFinalIdenticalUsageFrameStillClean(t *testing.T) {
    u := &streamTerminalUsage{allowInlineFinal: true}
    u.observe(new915FinishChunk(27, 1, 0))
    identical := adapter.StreamChunk{
        Usage: &adapter.UsageResponse{PromptTokens: 27, CompletionTokens: 1, TotalTokens: 28},
        Raw:   json.RawMessage(`{"id":"chatcmpl-915","choices":[],"usage":{"prompt_tokens":27,"completion_tokens":1,"total_tokens":28}}`),
    }
    u.observe(identical)
    if u.ambiguous {
        t.Fatal("byte-consistent usage-only frame after inline capture must stay clean")
    }
    if frame := u.frame(true); frame == nil {
        t.Fatal("clean stream must still emit the usage frame")
    }
}

// 915 handler-level: MLX inline final usage with an explicit client
// include_usage=true — the finish chunk forwards intact minus inline usage
// and exactly one authoritative usage-only frame lands before [DONE].
func Test915_HandlerMLXInlineUsageWithClientIncludeUsage(t *testing.T) {
    content := `{"id":"c915","object":"chat.completion.chunk","created":1700000000,"model":"qwen3.5-4b-4bit-mtp","choices":[{"index":0,"delta":{"content":"OK"}}]}`
    inlineFinish := `{"id":"c915","object":"chat.completion.chunk","created":1700000000,"model":"qwen3.5-4b-4bit-mtp","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":27,"completion_tokens":1,"total_tokens":28,"provenance":"final"}}`
    for _, tc := range []struct {
        name   string
        resume bool
        ticker bool
    }{
        {name: "plain"},
        {name: "plain_keepalive", ticker: true},
        {name: "resumable", resume: true},
    } {
        t.Run(tc.name, func(t *testing.T) {
            body, _ := runStream844(t, streamCase844{enabled: true, includeUsage: true, resume: tc.resume, ticker: tc.ticker}, content, inlineFinish, done844)
            type frame struct {
                Choices []json.RawMessage `json:"choices"`
                Usage   *struct {
                    Prompt     int `json:"prompt_tokens"`
                    Completion int `json:"completion_tokens"`
                    Total      int `json:"total_tokens"`
                } `json:"usage"`
                FinishReason *string `json:"-"`
            }
            var usageFrames []string
            var finishFrames []string
            lines := strings.Split(body, "\n")
            for i, line := range lines {
                data, ok := strings.CutPrefix(line, "data: ")
                if !ok || data == done844 {
                    continue
                }
                var f struct {
                    Choices []struct {
                        FinishReason *string `json:"finish_reason"`
                    } `json:"choices"`
                    Usage *struct {
                        Prompt     int `json:"prompt_tokens"`
                        Completion int `json:"completion_tokens"`
                        Total      int `json:"total_tokens"`
                    } `json:"usage"`
                }
                if err := json.Unmarshal([]byte(data), &f); err != nil {
                    t.Fatalf("bad SSE frame: %q", data)
                }
                if f.Usage != nil {
                    usageFrames = append(usageFrames, data)
                }
                for _, c := range f.Choices {
                    if c.FinishReason != nil {
                        finishFrames = append(finishFrames, data)
                    }
                }
                _ = i
            }
            if len(usageFrames) != 1 {
                t.Fatalf("expected exactly one usage-only frame, got %d: %s", len(usageFrames), body)
            }
            var u struct {
                Choices []json.RawMessage `json:"choices"`
                Usage   struct {
                    Prompt     int `json:"prompt_tokens"`
                    Completion int `json:"completion_tokens"`
                    Total      int `json:"total_tokens"`
                } `json:"usage"`
            }
            if err := json.Unmarshal([]byte(usageFrames[0]), &u); err != nil {
                t.Fatal(err)
            }
            if len(u.Choices) != 0 {
                t.Fatalf("usage frame must carry empty choices: %s", usageFrames[0])
            }
            if u.Usage.Prompt != 27 || u.Usage.Completion != 1 || u.Usage.Total != 28 {
                t.Fatalf("wrong usage numbers: %+v", u.Usage)
            }
            if !strings.Contains(body, "data: [DONE]\n") {
                t.Fatal("missing [DONE]")
            }
            doneIdx := strings.Index(body, "data: [DONE]\n")
            usageIdx := strings.Index(body, usageFrames[0])
            if usageIdx > doneIdx {
                t.Fatal("usage frame must precede [DONE]")
            }
            // Acceptance 2: the finish chunk forwards with inline usage removed.
            if len(finishFrames) != 1 {
                t.Fatalf("expected exactly one finish chunk, got %d: %s", len(finishFrames), body)
            }
            var ff struct {
                Usage *json.RawMessage `json:"usage"`
            }
            if err := json.Unmarshal([]byte(finishFrames[0]), &ff); err != nil {
                t.Fatal(err)
            }
            if ff.Usage != nil {
                t.Fatalf("forwarded finish chunk must not carry inline usage: %s", finishFrames[0])
            }
        })
    }
}
