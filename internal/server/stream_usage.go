package server

import (
    "bytes"
    "context"
    "encoding/json"
    "log/slog"
    "reflect"
    "strings"

    "github.com/fusion-gateway/fusion-gateway/internal/adapter"
)

type streamTerminalUsage struct {
    finished bool
    ambiguous bool
    candidate json.RawMessage
    allowMLXInline bool
    candidateInline bool
}

func isMLXUsageProvider(provider adapter.Provider, local bool) bool {
    _, typedMLX := provider.(*adapter.FusionMLXProvider)
    return typedMLX || (local && provider.Name() == "fusion-mlx")
}

func streamChatWithUsage(ctx context.Context, provider adapter.Provider, req *adapter.ChatRequest, enabled, local bool) (<-chan adapter.StreamChunk, error) {
    if !enabled || !isMLXUsageProvider(provider, local) || (req.StreamOptions != nil && req.StreamOptions.IncludeUsage) {
        return provider.StreamChat(ctx, req)
    }
    upstream := *req
    upstream.StreamOptions = &adapter.StreamOptions{IncludeUsage: true}
    ch, err := provider.StreamChat(ctx, &upstream)
    // The typed MLX adapter canonicalizes the model before slot admission.
    req.Model = upstream.Model
    return ch, err
}

func (u *streamTerminalUsage) observe(chunk adapter.StreamChunk) bool {
    if len(chunk.Error) != 0 && string(chunk.Error) != "null" {
        u.ambiguous = true
        return false
    }
    inline := len(chunk.Choices) != 0
    if chunk.Usage == nil || inline {
        if len(u.candidate) != 0 {
            u.ambiguous = true
        }
        finishedHere := false
        for _, choice := range chunk.Choices {
            if choice.FinishReason == nil || *choice.FinishReason == "" {
                continue
            }
            switch *choice.FinishReason {
            case "stop", "length", "tool_calls", "function_call", "content_filter":
                u.finished = true
                finishedHere = true
            default:
                u.ambiguous = true
            }
        }
        if !u.allowMLXInline || chunk.Usage == nil || !finishedHere || len(chunk.Choices) != 1 {
            return false
        }
    }
    if !u.finished || len(chunk.Raw) == 0 {
        return !inline
    }

    var frame struct {
        Choices *[]json.RawMessage `json:"choices"`
        Usage struct {
            Prompt *int `json:"prompt_tokens"`
            Completion *int `json:"completion_tokens"`
            Total *int `json:"total_tokens"`
            Provenance json.RawMessage `json:"provenance"`
            Details struct {
                Reasoning *int `json:"reasoning_tokens"`
            } `json:"completion_tokens_details"`
        } `json:"usage"`
    }
    err := json.Unmarshal(chunk.Raw, &frame)
    if inline && err == nil && string(frame.Usage.Provenance) != `"final"` {
        return false
    }
    if err != nil || frame.Choices == nil || len(*frame.Choices) != len(chunk.Choices) ||
        frame.Usage.Prompt == nil || frame.Usage.Completion == nil || frame.Usage.Total == nil ||
        *frame.Usage.Prompt < 0 || *frame.Usage.Completion < 0 || *frame.Usage.Total < *frame.Usage.Prompt ||
        *frame.Usage.Total-*frame.Usage.Prompt != *frame.Usage.Completion ||
        chunk.Usage.CachedTokenCount() < 0 || chunk.Usage.CachedTokenCount() > *frame.Usage.Prompt ||
        (frame.Usage.Details.Reasoning != nil && (*frame.Usage.Details.Reasoning < 0 || *frame.Usage.Details.Reasoning > *frame.Usage.Completion)) ||
        !uniqueStreamUsageKeys(json.NewDecoder(bytes.NewReader(chunk.Raw))) {
        u.ambiguous = true
        return !inline
    }
    candidate := chunk.Raw
    if inline {
        // MLX puts final usage on the finish chunk. Keep the finish choice on
        // the live stream, and convert only its usage into a terminal frame.
        var fields map[string]json.RawMessage
        if err := json.Unmarshal(chunk.Raw, &fields); err != nil {
            u.ambiguous = true
            return false
        }
        fields["choices"] = json.RawMessage("[]")
        candidate, err = json.Marshal(fields)
        if err != nil {
            u.ambiguous = true
            return false
        }
        slog.Debug("captured final usage from MLX finish chunk")
    }
    if len(u.candidate) != 0 && !bytes.Equal(u.candidate, candidate) {
        // If MLX sends both layouts, prefer the original usage-only frame
        // only when both report the same usage, including token details.
        if !u.candidateInline || inline || !equalStreamUsageObjects(u.candidate, candidate) {
            u.ambiguous = true
        }
    }
    u.candidate = candidate
    u.candidateInline = inline
    return !inline
}

func equalStreamUsageObjects(first, second []byte) bool {
    // Compare accounting fields, not MLX-specific timing and provenance.
    type counters struct {
        Prompt int `json:"prompt_tokens"`
        Completion int `json:"completion_tokens"`
        Total int `json:"total_tokens"`
        PromptDetails any `json:"prompt_tokens_details"`
        CompletionDetails any `json:"completion_tokens_details"`
    }
    decode := func(raw []byte) (counters, error) {
        var frame struct{ Usage counters }
        decoder := json.NewDecoder(bytes.NewReader(raw))
        decoder.UseNumber()
        err := decoder.Decode(&frame)
        return frame.Usage, err
    }
    a, errA := decode(first)
    b, errB := decode(second)
    return errA == nil && errB == nil && reflect.DeepEqual(a, b)
}

// Reject duplicate keys: Go may merge duplicate JSON objects while a client
// reads only the last one, so the forwarded bytes would not match validation.
func uniqueStreamUsageKeys(decoder *json.Decoder) bool {
    token, err := decoder.Token()
    if err != nil {
        return false
    }
    delim, ok := token.(json.Delim)
    if !ok {
        return true
    }
    switch delim {
    case '{':
        seen := make(map[string]struct{})
        for decoder.More() {
            key, err := decoder.Token()
            name, ok := key.(string)
            if err != nil || !ok {
                return false
            }
            name = strings.ToLower(name)
            if _, duplicate := seen[name]; duplicate || !uniqueStreamUsageKeys(decoder) {
                return false
            }
            seen[name] = struct{}{}
        }
    case '[':
        for decoder.More() {
            if !uniqueStreamUsageKeys(decoder) {
                return false
            }
        }
    default:
        return false
    }
    _, err = decoder.Token()
    return err == nil
}

func (u *streamTerminalUsage) frame(clean bool) []byte {
    if clean && !u.ambiguous && len(u.candidate) != 0 {
        return u.candidate
    }
    slog.Debug("authoritative stream usage unavailable", "upstream_done", clean, "ambiguous", u.ambiguous)
    return nil
}

func withoutInlineStreamUsage(chunk adapter.StreamChunk) adapter.StreamChunk {
    if chunk.Usage == nil {
        return chunk
    }
    chunk.Usage = nil
    if len(chunk.Raw) != 0 {
        var fields map[string]json.RawMessage
        if err := json.Unmarshal(chunk.Raw, &fields); err == nil {
            delete(fields, "usage")
            chunk.Raw, _ = json.Marshal(fields)
        } else {
            chunk.Raw = nil
        }
    }
    return chunk
}
