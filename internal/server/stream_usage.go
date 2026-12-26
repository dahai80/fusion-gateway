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
    // allowInlineFinal (#915, restores the #853 contract): local MLX attaches
    // its authoritative usage inline on the terminal finish chunk
    // (choices + usage in one frame) instead of a separate usage-only frame.
    // When set, such a chunk is captured as the candidate usage-only frame
    // (choices stripped) with the same strict validation; cloud providers
    // keep the fail-closed behavior where a choices-bearing chunk is never a
    // usage candidate.
    allowInlineFinal bool
    // inlineFinal marks the candidate as captured from an inline finish chunk
    // so a later usage-only frame is compared by usage numbers (some MLX
    // versions emit both) rather than raw bytes.
    inlineFinal bool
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

// isInlineFinalUsageProvider (#915, extended by #956): providers whose
// authoritative usage arrives inline on the terminal choices-bearing chunk.
// Local MLX attaches usage on the finish chunk; anthropic-protocol upstreams
// put their spec-defined usage on the terminal message_delta event, which
// the OpenAI-wire conversion turns into the same shape. Cloud OpenAI-compat
// providers keep the fail-closed behavior (#853): their inline usage is
// never a candidate. Mirrors the typedMLX/configuredMLX decision in
// streamChatWithUsage.
func isInlineFinalUsageProvider(provider adapter.Provider, local bool) bool {
    if _, ok := provider.(*adapter.FusionMLXProvider); ok {
        return true
    }
    if _, ok := provider.(*adapter.AnthropicProvider); ok {
        return true
    }
    return local && provider.Name() == "fusion-mlx"
}

func (u *streamTerminalUsage) observe(chunk adapter.StreamChunk) bool {
    if len(chunk.Error) != 0 && string(chunk.Error) != "null" {
        u.ambiguous = true
        return false
    }
    if chunk.Usage == nil || len(chunk.Choices) != 0 {
        hasFinish := false
        for _, choice := range chunk.Choices {
            if choice.FinishReason == nil || *choice.FinishReason == "" {
                continue
            }
            hasFinish = true
            switch *choice.FinishReason {
            case "stop", "length", "tool_calls", "function_call", "content_filter":
                u.finished = true
            default:
                u.ambiguous = true
            }
        }
        // #915: inline MLX FINAL usage rides the terminal finish chunk (it
        // carries a finish_reason). Inline usage on a non-terminal chunk is
        // not authoritative — ignore it like any other choices-bearing chunk.
        if chunk.Usage != nil && hasFinish && u.allowInlineFinal {
            u.captureInlineFinal(chunk)
            return false
        }
        if len(u.candidate) != 0 {
            u.ambiguous = true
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
        // #915: after an inline capture the bytes differ by construction
        // (choices were stripped); compare usage numbers instead. A
        // consistent usage-only frame replaces the candidate with its clean
        // OpenAI-wire bytes.
        if !(u.inlineFinal && u.sameUsageNumbers(u.candidate, chunk)) {
            u.ambiguous = true
        }
    }
    u.candidate = chunk.Raw
    return true
}

// captureInlineFinal (#915) turns an MLX finish chunk carrying inline usage
// into the candidate usage-only frame: choices deleted, the rest of the
// upstream bytes preserved, then validated through the same strict path as a
// native usage-only frame. Any second capture must repeat the same numbers.
func (u *streamTerminalUsage) captureInlineFinal(chunk adapter.StreamChunk) {
    if len(u.candidate) != 0 {
        if !u.sameUsageNumbers(u.candidate, chunk) {
            u.ambiguous = true
        }
        return
    }
    var fields map[string]json.RawMessage
    if err := json.Unmarshal(chunk.Raw, &fields); err != nil {
        u.ambiguous = true
        return
    }
    // The strict validation below requires an explicit (possibly empty)
    // choices member — OpenAI usage-only frames always carry "choices":[].
    fields["choices"] = json.RawMessage("[]")
    data, err := json.Marshal(fields)
    if err != nil {
        u.ambiguous = true
        return
    }
    probe := streamTerminalUsage{finished: true}
    synthetic := chunk
    synthetic.Choices = nil
    synthetic.Raw = data
    if !probe.observe(synthetic) || probe.ambiguous || len(probe.candidate) == 0 {
        u.ambiguous = true
        return
    }
    u.candidate = data
    u.inlineFinal = true
}

// sameUsageNumbers reports whether the candidate frame and the chunk carry
// identical prompt/completion/total usage.
func (u *streamTerminalUsage) sameUsageNumbers(candidate json.RawMessage, chunk adapter.StreamChunk) bool {
    var frame struct {
        Usage struct {
            Prompt     *int `json:"prompt_tokens"`
            Completion *int `json:"completion_tokens"`
            Total      *int `json:"total_tokens"`
        } `json:"usage"`
    }
    if err := json.Unmarshal(candidate, &frame); err != nil {
        return false
    }
    usage := chunk.Usage
    return frame.Usage.Prompt != nil && frame.Usage.Completion != nil && frame.Usage.Total != nil &&
        *frame.Usage.Prompt == usage.PromptTokens &&
        *frame.Usage.Completion == usage.CompletionTokens &&
        *frame.Usage.Total == usage.TotalTokens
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
