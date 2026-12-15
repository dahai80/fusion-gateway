package server

import (
    "bytes"
    "context"
    "encoding/json"
    "log/slog"
    "strings"

    "github.com/fusion-gateway/fusion-gateway/internal/adapter"
)

type streamTerminalUsage struct {
    finished bool
    ambiguous bool
    candidate json.RawMessage
}

func streamChatWithUsage(ctx context.Context, provider adapter.Provider, req *adapter.ChatRequest, enabled, local bool) (<-chan adapter.StreamChunk, error) {
    _, typedMLX := provider.(*adapter.FusionMLXProvider)
    configuredMLX := local && provider.Name() == "fusion-mlx"
    if (!typedMLX && !configuredMLX) || !enabled || (req.StreamOptions != nil && req.StreamOptions.IncludeUsage) {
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
    if chunk.Usage == nil || len(chunk.Choices) != 0 {
        if len(u.candidate) != 0 {
            u.ambiguous = true
        }
        for _, choice := range chunk.Choices {
            if choice.FinishReason == nil || *choice.FinishReason == "" {
                continue
            }
            switch *choice.FinishReason {
            case "stop", "length", "tool_calls", "function_call", "content_filter":
                u.finished = true
            default:
                u.ambiguous = true
            }
        }
        return false
    }
    if !u.finished || len(chunk.Raw) == 0 {
        return true
    }

    var frame struct {
        Choices *[]json.RawMessage `json:"choices"`
        Usage struct {
            Prompt *int `json:"prompt_tokens"`
            Completion *int `json:"completion_tokens"`
            Total *int `json:"total_tokens"`
            Details struct {
                Reasoning *int `json:"reasoning_tokens"`
            } `json:"completion_tokens_details"`
        } `json:"usage"`
    }
    if err := json.Unmarshal(chunk.Raw, &frame); err != nil || frame.Choices == nil || len(*frame.Choices) != 0 ||
        frame.Usage.Prompt == nil || frame.Usage.Completion == nil || frame.Usage.Total == nil ||
        *frame.Usage.Prompt < 0 || *frame.Usage.Completion < 0 || *frame.Usage.Total < *frame.Usage.Prompt ||
        *frame.Usage.Total-*frame.Usage.Prompt != *frame.Usage.Completion ||
        chunk.Usage.CachedTokenCount() < 0 || chunk.Usage.CachedTokenCount() > *frame.Usage.Prompt ||
        (frame.Usage.Details.Reasoning != nil && (*frame.Usage.Details.Reasoning < 0 || *frame.Usage.Details.Reasoning > *frame.Usage.Completion)) ||
        !uniqueStreamUsageKeys(json.NewDecoder(bytes.NewReader(chunk.Raw))) {
        u.ambiguous = true
        return true
    }
    if len(u.candidate) != 0 && !bytes.Equal(u.candidate, chunk.Raw) {
        u.ambiguous = true
    }
    u.candidate = chunk.Raw
    return true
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
