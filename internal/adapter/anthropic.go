package adapter

import (
    "bytes"
    "context"
    "encoding/json"
    "errors"
    "fmt"
    "io"
    "log/slog"

	"github.com/fusion-gateway/fusion-gateway/internal/safego"
    "net/http"
    "strings"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/httpx"
)

type AnthropicMessage struct {
    Role    string                 `json:"role"`
    Content []AnthropicContentBlock `json:"content"`
}

// UnmarshalJSON accepts Anthropic message content in either form: a plain
// string ("content":"hi") or an array of content blocks. The real Anthropic
// API permits both; a strict []ContentBlock type rejected string content with
// "Invalid JSON", breaking Claude SDK / string-form clients (#acceptance: dual
// protocol). A string is normalized to a single text block so downstream
// consumers (which expect []AnthropicContentBlock) stay unchanged.
func (m *AnthropicMessage) UnmarshalJSON(data []byte) error {
    type alias AnthropicMessage
    var raw struct {
        alias
        Content json.RawMessage `json:"content"`
    }
    if err := json.Unmarshal(data, &raw); err != nil {
        return err
    }
    m.Role = raw.alias.Role
    if len(raw.Content) == 0 {
        return nil
    }
    trimmed := bytes.TrimSpace(raw.Content)
    if len(trimmed) > 0 && trimmed[0] == '"' {
        var s string
        if err := json.Unmarshal(trimmed, &s); err != nil {
            return err
        }
        m.Content = []AnthropicContentBlock{{Type: "text", Text: s}}
        return nil
    }
    var blocks []AnthropicContentBlock
    if err := json.Unmarshal(trimmed, &blocks); err != nil {
        return err
    }
    m.Content = blocks
    return nil
}

type AnthropicContentBlock struct {
    Type string `json:"type"`
    Text string `json:"text,omitempty"`
    Source *AnthropicImageSource `json:"source,omitempty"`
    ID    string          `json:"id,omitempty"`
    Name  string          `json:"name,omitempty"`
    Input json.RawMessage `json:"input,omitempty"`
    ToolUseID   string      `json:"tool_use_id,omitempty"`
    ACContent   interface{} `json:"content,omitempty"`
    IsError     bool        `json:"is_error,omitempty"`
    Thinking string `json:"thinking,omitempty"`
    Signature string `json:"signature,omitempty"`
    Data string `json:"data,omitempty"`
}

func (b AnthropicContentBlock) MarshalJSON() ([]byte, error) {
    type alias AnthropicContentBlock
    raw, err := json.Marshal(alias(b))
    if err != nil {
        return nil, err
    }
    if b.Type != "text" && b.Type != "thinking" {
        return raw, nil
    }
    var fields map[string]json.RawMessage
    if err := json.Unmarshal(raw, &fields); err != nil {
        return nil, err
    }
    if b.Type == "text" {
        if _, ok := fields["text"]; !ok {
            fields["text"] = json.RawMessage(`""`)
        }
    } else {
        if _, ok := fields["thinking"]; !ok {
            fields["thinking"] = json.RawMessage(`""`)
        }
        if _, ok := fields["signature"]; !ok {
            fields["signature"] = json.RawMessage(`""`)
        }
    }
    return json.Marshal(fields)
}

type AnthropicImageSource struct {
    Type      string `json:"type"`
    MediaType string `json:"media_type"`
    Data      string `json:"data,omitempty"`
    URL       string `json:"url,omitempty"`
}

type AnthropicTool struct {
    Type        string          `json:"type,omitempty"`
    Name        string          `json:"name"`
    Description string          `json:"description,omitempty"`
    // omitempty (#811): server-side tools carry no input_schema; emitting
    // "input_schema":null for them would make strict upstreams reject.
    InputSchema json.RawMessage `json:"input_schema,omitempty"`
    // Extra (#811): verbatim passthrough fields for server-side tool
    // entries (max_uses, web_search config, ...) — merged on top of the
    // base fields at marshal time. Empty for function tools.
    Extra map[string]json.RawMessage `json:"-"`
}

// MarshalJSON merges the Extra passthrough fields into the base tool
// object without overwriting any base field.
func (t AnthropicTool) MarshalJSON() ([]byte, error) {
    type alias AnthropicTool
    b, err := json.Marshal(alias(t))
    if err != nil {
        return nil, err
    }
    if len(t.Extra) == 0 {
        return b, nil
    }
    m := map[string]json.RawMessage{}
    if err := json.Unmarshal(b, &m); err != nil {
        return nil, err
    }
    for k, v := range t.Extra {
        if _, exists := m[k]; !exists {
            m[k] = v
        }
    }
    return json.Marshal(m)
}

type AnthropicThinkingConfig struct {
    Type         string `json:"type"`
    BudgetTokens int    `json:"budget_tokens,omitempty"`
}

type AnthropicRequest struct {
    Model       string                   `json:"model"`
    RouteHealthModel string              `json:"-"`
    Messages    []AnthropicMessage       `json:"messages"`
    System      interface{}              `json:"system,omitempty"`
    MaxTokens   int                      `json:"max_tokens"`
    Stream      bool                     `json:"stream"`
    Tools       []AnthropicTool          `json:"tools,omitempty"`
    ToolChoice  interface{}              `json:"tool_choice,omitempty"`
    Thinking    *AnthropicThinkingConfig `json:"thinking,omitempty"`
    Temperature *float64                 `json:"temperature,omitempty"`
    TopP        *float64                 `json:"top_p,omitempty"`
    StopSequences []string              `json:"stop_sequences,omitempty"`
    Metadata    interface{}              `json:"metadata,omitempty"`
}

type AnthropicResponse struct {
    ID           string                  `json:"id"`
    Type         string                  `json:"type"`
    Role         string                  `json:"role"`
    Content      []AnthropicContentBlock `json:"content"`
    Model        string                  `json:"model"`
    StopReason   string                  `json:"stop_reason"`
    StopSequence *string                 `json:"stop_sequence,omitempty"`
    Usage        AnthropicUsage          `json:"usage"`
    UpstreamMessageStop bool             `json:"-"`
}

type AnthropicUsage struct {
    InputTokens  int `json:"input_tokens"`
    OutputTokens int `json:"output_tokens"`
    CacheCreationInputTokens int `json:"cache_creation_input_tokens,omitempty"`
    CacheReadInputTokens     int `json:"cache_read_input_tokens,omitempty"`
}

type AnthropicStreamEvent struct {
    Type         string                 `json:"type"`
    Message      *AnthropicResponse     `json:"message,omitempty"`
    // Index carries the content-block position for content_block_start /
    // content_block_delta / content_block_stop events. On INPUT (unmarshal)
    // it reads upstream "index" including 0 regardless of omitempty. On OUTPUT
    // MarshalJSON emits it explicitly for block-scoped events only (issue #46):
    // omitempty would drop index 0 and break claude code's block matching
    // ("Content block not found"), while message-scoped events (message_start
    // etc.) must NOT carry an index per the Anthropic SSE spec.
    Index        int                    `json:"index,omitempty"`
    ContentBlock *AnthropicContentBlock `json:"content_block,omitempty"`
    Delta        json.RawMessage        `json:"delta,omitempty"`
    Usage        *AnthropicUsage        `json:"usage,omitempty"`
    MessageID    string                 `json:"message_id,omitempty"`
    Model        string                 `json:"model,omitempty"`
    StopReason   string                 `json:"stop_reason,omitempty"`
    StopSequence *string                `json:"stop_sequence,omitempty"`
    // Raw carries the verbatim upstream "data:" payload bytes for N3 raw
    // passthrough. json:"-" so it never serializes. The native stream forward
    // loop emits Raw directly for events that need no in-process transform,
    // skipping the per-frame json.Marshal (the audit's per-frame serialization
    // burn). Block-scoped events (content_block_start/delta/stop) are excluded
    // from raw passthrough: MarshalJSON injects a missing "index":0 (issue
    // #46), and emitting raw bytes that omit index would regress that fix for
    // upstreams that drop it.
    Raw json.RawMessage `json:"-"`
}

// MarshalJSON emits the event per the Anthropic SSE spec. Block-scoped events
// (content_block_start / content_block_delta / content_block_stop) always carry
// an explicit "index", even when 0 — omitting index 0 broke claude code's
// content-block matching ("Content block not found", issue #46). Message-scoped
// events never carry an index. Implemented via alias marshal to avoid recursion.
func (e AnthropicStreamEvent) MarshalJSON() ([]byte, error) {
    type alias AnthropicStreamEvent
    raw, err := json.Marshal(alias(e))
    if err != nil {
        return nil, err
    }
    if e.Type != "content_block_start" && e.Type != "content_block_delta" && e.Type != "content_block_stop" {
        return raw, nil
    }
    // Block-scoped event: ensure "index" present even when 0.
    var m map[string]json.RawMessage
    if err := json.Unmarshal(raw, &m); err != nil {
        return raw, nil
    }
    if _, ok := m["index"]; ok {
        return raw, nil
    }
    m["index"] = json.RawMessage("0")
    return json.Marshal(m)
}

type AnthropicProvider struct {
    name            string
    baseURL         string
    apiKey          string
    apiVersion      string
    httpClient      *http.Client
    streamHTTPClient *http.Client
}

func NewAnthropicProvider(name string, backendCfg config.BackendConfig) *AnthropicProvider {
    timeout := backendCfg.Timeout
    if timeout == 0 {
        timeout = 120 * time.Second
    }
    // B5: both clients route through TransportForBackend so Anthropic inherits
    // the same pool tuning (MaxIdleConnsPerHost 64, RR11 MaxConnsPerHost cap)
    // and UDS dialing as the other providers. The prior hand-rolled transports
    // bypassed this: the non-stream client got http.DefaultTransport
    // (MaxIdleConnsPerHost=2, MaxConnsPerHost=0/unlimited — redialing TLS on
    // every 3rd concurrent request AND no FD bound) and the stream transport
    // had no idle pool at all. With socket_path set (UDS convention) the old
    // code silently ignored it and dialed TCP at http://unix/, failing.
    //
    // streamHTTPClient: no overall Timeout (http.Client.Timeout caps the full
    // request incl. body read, which truncates long reasoning streams at 120s).
    // We clone TransportForBackend's *http.Transport and set
    // ResponseHeaderTimeout so a dead upstream still fails fast at TTFB, while
    // the streamed body runs unbounded until the upstream closes it naturally.
    // Client cancellation (ctx) still applies. Non-stream Messages keeps the
    // bounded httpClient.
    baseTransport := TransportForBackend(backendCfg)
    streamTransport, ok := baseTransport.(*http.Transport)
    if !ok {
        slog.Warn("TransportForBackend not *http.Transport, stream client cannot set ResponseHeaderTimeout", "backend", backendCfg.BaseURL)
        streamTransport = &http.Transport{ResponseHeaderTimeout: httpx.ResolveResponseHeaderTimeout(backendCfg), Proxy: http.ProxyFromEnvironment}
    } else {
        streamTransport = streamTransport.Clone()
        streamTransport.ResponseHeaderTimeout = httpx.ResolveResponseHeaderTimeout(backendCfg)
    }
    return &AnthropicProvider{
        name:             name,
        baseURL:          backendCfg.BaseURL,
        apiKey:           backendCfg.APIKey,
        apiVersion:       "2023-06-01",
        httpClient:       &http.Client{Timeout: timeout, Transport: baseTransport},
        streamHTTPClient: &http.Client{Timeout: 0, Transport: streamTransport},
    }
}

func (p *AnthropicProvider) Name() string { return p.name }

func (p *AnthropicProvider) HealthCheck(ctx context.Context) error { return nil }

// anthropicErrorFromBody renders a non-2xx anthropic-type response body
// for an error message (#494): a JSON error envelope
// {"type":"error","error":{"type","message"}} is parsed and surfaced as
// "type: message" — the raw envelope JSON never rides into the
// client-facing error. Anything else falls back to the truncated raw body.
func anthropicErrorFromBody(body []byte) string {
    var envelope struct {
        Error struct {
            Type    string `json:"type"`
            Message string `json:"message"`
        } `json:"error"`
    }
    if err := json.Unmarshal(body, &envelope); err == nil && envelope.Error.Message != "" {
        if envelope.Error.Type != "" {
            return envelope.Error.Type + ": " + envelope.Error.Message
        }
        return envelope.Error.Message
    }
    return TruncateForError(body)
}

func (p *AnthropicProvider) Chat(ctx context.Context, req *ChatRequest) (*ChatResponse, error) {
    antReq := OpenAIToAnthropic(req)
    antReq.Stream = false
    body, err := json.Marshal(antReq)
    if err != nil {
        return nil, fmt.Errorf("marshal anthropic request: %w", err)
    }
    httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/v1/messages", bytes.NewReader(body))
    if err != nil {
        return nil, fmt.Errorf("create anthropic request: %w", err)
    }
    p.setHeaders(httpReq)
    InjectFusionHeaders(ctx, httpReq)
    resp, err := p.httpClient.Do(httpReq)
    if err != nil {
        return nil, fmt.Errorf("anthropic request failed: %w", err)
    }
    defer resp.Body.Close()
    if resp.StatusCode != http.StatusOK {
        respBody := ReadErrorBody(resp)
        return nil, fmt.Errorf("anthropic returned status %d: %s", resp.StatusCode, anthropicErrorFromBody(respBody))
    }
    var antResp AnthropicResponse
    if err := json.NewDecoder(LimitResponseReader(resp.Body)).Decode(&antResp); err != nil {
        return nil, fmt.Errorf("decode anthropic response: %w", err)
    }
    return AnthropicToOpenAI(&antResp), nil
}

func (p *AnthropicProvider) StreamChat(ctx context.Context, req *ChatRequest) (<-chan StreamChunk, error) {
    antReq := OpenAIToAnthropic(req)
    antReq.Stream = true
    body, err := json.Marshal(antReq)
    if err != nil {
        return nil, fmt.Errorf("marshal anthropic stream request: %w", err)
    }
    httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/v1/messages", bytes.NewReader(body))
    if err != nil {
        return nil, fmt.Errorf("create anthropic stream request: %w", err)
    }
    p.setHeaders(httpReq)
    InjectFusionHeaders(ctx, httpReq)
    resp, err := p.streamHTTPClient.Do(httpReq)
    if err != nil {
        return nil, fmt.Errorf("anthropic stream request failed: %w", err)
    }
    if resp.StatusCode != http.StatusOK {
        respBody := ReadErrorBody(resp)
        resp.Body.Close()
        return nil, fmt.Errorf("anthropic stream returned status %d: %s", resp.StatusCode, anthropicErrorFromBody(respBody))
    }
    ch := make(chan StreamChunk, 64)
    safego.Go("anthropic_stream", func() {
        defer close(ch)
        defer resp.Body.Close()
        // RR8: ctx-watcher closes resp.Body on client cancel, unblocking the
        // body.Read inside parseAnthropicSSE. A stalled upstream keeps Read
        // blocked — ctx.Done() is only checked on the send arm, so a stall
        // that never delivers a byte hangs the goroutine + connection + slot
        // until the 180s watchdog. Closing the body forces an immediate read
        // error and a clean exit. Mirrors node_adapter.go.
        stopBodyWatch := make(chan struct{})
        defer close(stopBodyWatch)
        safego.Go("anthropic_stream_cancel_watch", func() {
            select {
            case <-ctx.Done():
                slog.Debug("anthropic stream canceled by client, closing body", "error", ctx.Err())
                resp.Body.Close()
            case <-stopBodyWatch:
            }
        })
        p.parseAnthropicSSE(ctx, resp.Body, ch, req.Model)
    })
    return ch, nil
}

func (p *AnthropicProvider) Messages(ctx context.Context, req *AnthropicRequest) (*AnthropicResponse, error) {
    req.Stream = false
    body, err := json.Marshal(req)
    if err != nil {
        return nil, fmt.Errorf("marshal anthropic messages request: %w", err)
    }
    httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/v1/messages", bytes.NewReader(body))
    if err != nil {
        return nil, fmt.Errorf("create anthropic messages request: %w", err)
    }
    p.setHeaders(httpReq)
    InjectFusionHeaders(ctx, httpReq)
    resp, err := p.httpClient.Do(httpReq)
    if err != nil {
        return nil, fmt.Errorf("anthropic messages request failed: %w", err)
    }
    defer resp.Body.Close()
    if resp.StatusCode != http.StatusOK {
        httpErr := extractUpstreamError(resp)
        slog.Error("anthropic messages upstream returned error", "status", resp.StatusCode, "request_id", httpErr.RequestID)
        return nil, httpErr
    }
    var antResp AnthropicResponse
    if err := json.NewDecoder(LimitResponseReader(resp.Body)).Decode(&antResp); err != nil {
        return nil, fmt.Errorf("decode anthropic messages response: %w", err)
    }
    return &antResp, nil
}

func (p *AnthropicProvider) StreamMessages(ctx context.Context, req *AnthropicRequest) (<-chan AnthropicStreamEvent, error) {
    req.Stream = true
    body, err := json.Marshal(req)
    if err != nil {
        return nil, fmt.Errorf("marshal anthropic stream messages request: %w", err)
    }
    httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/v1/messages", bytes.NewReader(body))
    if err != nil {
        return nil, fmt.Errorf("create anthropic stream messages request: %w", err)
    }
    p.setHeaders(httpReq)
    InjectFusionHeaders(ctx, httpReq)
    resp, err := p.streamHTTPClient.Do(httpReq)
    if err != nil {
        return nil, fmt.Errorf("anthropic stream messages failed: %w", err)
    }
    if resp.StatusCode != http.StatusOK {
        httpErr := extractUpstreamError(resp)
        resp.Body.Close()
        slog.Error("anthropic stream messages upstream returned error", "status", resp.StatusCode, "request_id", httpErr.RequestID)
        return nil, httpErr
    }
    ch := make(chan AnthropicStreamEvent, 64)
    safego.Go("anthropic_stream", func() {
        defer close(ch)
        defer resp.Body.Close()
        // RR8: ctx-watcher closes resp.Body on client cancel, unblocking the
        // body.Read inside parseAnthropicStreamEvents. A stalled upstream keeps
        // Read blocked — ctx.Done() is only checked on the send arm, so a stall
        // that never delivers a byte hangs the goroutine + connection + slot
        // until the 180s watchdog. Closing the body forces an immediate read
        // error and a clean exit. Mirrors node_adapter.go.
        stopBodyWatch := make(chan struct{})
        defer close(stopBodyWatch)
        safego.Go("anthropic_stream_cancel_watch", func() {
            select {
            case <-ctx.Done():
                slog.Debug("anthropic stream messages canceled by client, closing body", "error", ctx.Err())
                resp.Body.Close()
            case <-stopBodyWatch:
            }
        })
        parseAnthropicStreamEvents(ctx, resp.Body, ch)
    })
    return ch, nil
}

func (p *AnthropicProvider) Embedding(ctx context.Context, req *EmbeddingRequest) (*EmbeddingResponse, error) {
    return nil, fmt.Errorf("anthropic: embeddings not supported")
}

func (p *AnthropicProvider) Rerank(ctx context.Context, req *RerankRequest) (*RerankResponse, error) {
    return nil, fmt.Errorf("anthropic: rerank not supported")
}

func (p *AnthropicProvider) ListModels(ctx context.Context) ([]ModelInfo, error) {
    return []ModelInfo{
        {ID: "claude-3-5-sonnet-20241022", Object: "model", OwnedBy: "anthropic"},
        {ID: "claude-3-5-haiku-20241022", Object: "model", OwnedBy: "anthropic"},
        {ID: "claude-3-opus-20240229", Object: "model", OwnedBy: "anthropic"},
        {ID: "claude-sonnet-4-20250514", Object: "model", OwnedBy: "anthropic"},
        {ID: "claude-opus-4-20250514", Object: "model", OwnedBy: "anthropic"},
    }, nil
}

func (p *AnthropicProvider) setHeaders(req *http.Request) {
    req.Header.Set("Content-Type", "application/json")
    req.Header.Set("x-api-key", p.apiKey)
    req.Header.Set("anthropic-version", p.apiVersion)
}

func (p *AnthropicProvider) parseAnthropicSSE(ctx context.Context, body io.Reader, ch chan<- StreamChunk, model string) {
    var outputTokens int
    // #956: message_start carries the authoritative prompt usage; the
    // terminal message_delta chunk must forward it, not a zero prompt.
    var inputTokens int
    var msgID string
    buf := make([]byte, 4096)
    var lineBuf []byte
    const maxLineSize = 1 << 20 // 1 MiB cap per line to prevent unbounded growth
    for {
        n, err := body.Read(buf)
        if n > 0 {
            lineBuf = append(lineBuf, buf[:n]...)
            if len(lineBuf) > maxLineSize {
                // B6: close the stream on over-limit instead of silently
                // dropping buffered bytes (lineBuf=nil) and resyncing
                // mid-JSON. See openai_compatible.go parseSSEStream B6 note.
                slog.Error("anthropic sse line exceeded max size, closing stream", "size", len(lineBuf), "max", maxLineSize)
                return
            }
        }
        for {
            idx := bytes.IndexByte(lineBuf, byte('\n'))
            if idx < 0 {
                break
            }
            line := string(bytes.TrimSpace(lineBuf[:idx]))
            lineBuf = lineBuf[idx+1:]
            if line == "" || strings.HasPrefix(line, ":") {
                continue
            }
            // SSE spec: the field value follows the colon, with one
            // optional leading space. Some providers (atlaswork) emit
            // "data:{...}" with no space and were silently dropped here.
            if !strings.HasPrefix(line, "data:") {
                continue
            }
            data := strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " ")
            if data == "[DONE]" {
                return
            }
            var event AnthropicStreamEvent
            if err := json.Unmarshal([]byte(data), &event); err != nil {
                slog.Warn("anthropic sse unmarshal error", "error", err, "data", data)
                continue
            }
            switch event.Type {
            case "message_start":
                if event.Message != nil {
                    msgID = event.Message.ID
                    outputTokens = event.Message.Usage.OutputTokens
                    inputTokens = event.Message.Usage.InputTokens
                }
            case "content_block_start":
                // #580: tool_use blocks were silently dropped — streamed
                // tool-use requests produced a text preface and zero
                // delta.tool_calls while the non-stream path returned them
                // intact. Emit the OpenAI tool_calls delta start; a block
                // carrying a complete `input` (upstreams that skip
                // input_json_delta) seeds the arguments directly.
                if event.ContentBlock != nil && event.ContentBlock.Type == "tool_use" {
                    args := ""
                    if s := string(event.ContentBlock.Input); s != "" && s != "{}" && s != "null" {
                        args = s
                    }
                    chunk := StreamChunk{
                        ID:      msgID,
                        Object:  "chat.completion.chunk",
                        Created: time.Now().Unix(),
                        Model:   model,
                        Choices: []ChoiceDelta{{
                            Index: 0,
                            Delta: map[string]any{"tool_calls": []map[string]any{{
                                "index": event.Index,
                                "id":    event.ContentBlock.ID,
                                "type":  "function",
                                "function": map[string]any{
                                    "name":      event.ContentBlock.Name,
                                    "arguments": args,
                                },
                            }}},
                        }},
                    }
                    select {
                    case ch <- chunk:
                    case <-ctx.Done():
                        slog.Warn("anthropic sse content_block_start send aborted: client canceled", "error", ctx.Err())
                        return
                    }
                }
            case "content_block_delta":
                var delta struct {
                    Type        string `json:"type"`
                    Text        string `json:"text,omitempty"`
                    PartialJSON string `json:"partial_json,omitempty"`
                }
                if err := json.Unmarshal(event.Delta, &delta); err == nil {
                    // #580: input_json_delta appends streamed tool arguments.
                    if delta.Type == "text_delta" {
                        chunk := StreamChunk{
                            ID:      msgID,
                            Object:  "chat.completion.chunk",
                            Created: time.Now().Unix(),
                            Model:   model,
                            Choices: []ChoiceDelta{{
                                Index: event.Index,
                                Delta: map[string]string{"role": "assistant", "content": delta.Text},
                            }},
                        }
                        select {
                        case ch <- chunk:
                        case <-ctx.Done():
                            slog.Warn("anthropic sse content_block_delta send aborted: client canceled", "error", ctx.Err())
                            return
                        }
                    } else if delta.Type == "input_json_delta" && delta.PartialJSON != "" {
                        chunk := StreamChunk{
                            ID:      msgID,
                            Object:  "chat.completion.chunk",
                            Created: time.Now().Unix(),
                            Model:   model,
                            Choices: []ChoiceDelta{{
                                Index: 0,
                                Delta: map[string]any{"tool_calls": []map[string]any{{
                                    "index": event.Index,
                                    "function": map[string]any{
                                        "arguments": delta.PartialJSON,
                                    },
                                }}},
                            }},
                        }
                        select {
                        case ch <- chunk:
                        case <-ctx.Done():
                            slog.Warn("anthropic sse input_json_delta send aborted: client canceled", "error", ctx.Err())
                            return
                        }
                    }
                }
            case "message_delta":
                if event.Usage != nil {
                    outputTokens = event.Usage.OutputTokens
                }
                // #580: the Anthropic SSE spec puts stop_reason INSIDE the
                // delta object ("delta":{"stop_reason":"tool_use"}) — the old
                // code read only the top-level field, which real upstreams
                // never set, so every finish_reason degraded to "stop".
                // Prefer the delta value, fall back to the top-level field
                // (tolerates non-conforming relays that hoist it).
                stopReason := event.StopReason
                if event.Delta != nil {
                    var md struct {
                        StopReason string `json:"stop_reason"`
                    }
                    if err := json.Unmarshal(event.Delta, &md); err == nil && md.StopReason != "" {
                        stopReason = md.StopReason
                    }
                }
                // Anthropic stop_reason → OpenAI finish_reason. tool_use maps
                // to tool_calls so clients honor the pending tool call
                // instead of treating the turn as finished; max_tokens is
                // OpenAI's truncation marker (length); anything else is a
                // plain stop.
                fr := "stop"
                switch stopReason {
                case "tool_use":
                    fr = "tool_calls"
                case "max_tokens":
                    fr = "length"
                case "end_turn", "stop_sequence":
                    fr = "stop"
                case "":
                    fr = "stop"
                default:
                    fr = stopReason
                }
                chunk := StreamChunk{
                    ID:      msgID,
                    Object:  "chat.completion.chunk",
                    Created: time.Now().Unix(),
                    Model:   model,
                    Choices: []ChoiceDelta{{
                        Index:        0,
                        FinishReason: &fr,
                    }},
                    Usage: &UsageResponse{
                        PromptTokens:     inputTokens,
                        CompletionTokens: outputTokens,
                        TotalTokens:      inputTokens + outputTokens,
                    },
                }
                // #956: carry the wire bytes so the relay's inline-usage
                // capture (#915) can validate the terminal usage — a nil Raw
                // would make captureInlineFinal fail its strict validation
                // and drop the usage entirely.
                if raw, err := json.Marshal(chunk); err == nil {
                    chunk.Raw = raw
                }
                select {
                case ch <- chunk:
                case <-ctx.Done():
                    slog.Warn("anthropic sse message_delta send aborted: client canceled", "error", ctx.Err())
                    return
                }
            case "message_stop":
                // #956: surface the protocol terminal as the same [DONE]
                // sentinel chunk the OpenAI-wire parsers emit, so the relay
                // treats an anthropic stream end as a clean upstream
                // completion (usage frame gating) instead of a bare EOF.
                select {
                case ch <- StreamChunk{Raw: json.RawMessage("[DONE]")}:
                case <-ctx.Done():
                    slog.Debug("anthropic sse message_stop send aborted: client canceled")
                }
                return
            }
        }
        if err != nil {
            if err != io.EOF && !errors.Is(err, context.Canceled) {
                slog.Error("anthropic sse read error", "error", err)
            } else {
                slog.Debug("anthropic sse read ended", "error", err)
            }
            break
        }
    }
}

func parseAnthropicStreamEvents(ctx context.Context, body io.Reader, ch chan<- AnthropicStreamEvent) {
    buf := make([]byte, 4096)
    var lineBuf []byte
    const maxLineSize = 1 << 20 // 1 MiB cap per line to prevent unbounded growth
    for {
        n, err := body.Read(buf)
        if n > 0 {
            lineBuf = append(lineBuf, buf[:n]...)
            if len(lineBuf) > maxLineSize {
                // B6: returning (not lineBuf=nil) closes the channel — the
                // client observes truncation rather than the parser silently
                // dropping buffered bytes and resyncing mid-JSON. The old
                // lineBuf=nil kept reading from an arbitrary byte offset,
                // producing half-JSON "data:" lines forever with no resync
                // marker (SSE has no length framing).
                // Mirrors openai_compatible.go:287 parseSSEStream.
                slog.Error("anthropic stream event line exceeded max size, closing stream", "size", len(lineBuf), "max", maxLineSize)
                return
            }
        }
        for {
            idx := bytes.IndexByte(lineBuf, 10)
            if idx < 0 { break }
            line := string(bytes.TrimSpace(lineBuf[:idx]))
            lineBuf = lineBuf[idx+1:]
            if line == "" || strings.HasPrefix(line, ":") { continue }
            if !strings.HasPrefix(line, "data:") { continue }
            data := strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " ")
            if data == "[DONE]" { return }
            var event AnthropicStreamEvent
            if err := json.Unmarshal([]byte(data), &event); err != nil {
                slog.Warn("anthropic stream event unmarshal error", "error", err)
                select {
                case ch <- AnthropicStreamEvent{Type: "error"}:
                case <-ctx.Done():
                }
                continue
            }
            // N3: keep the verbatim upstream payload so the forward loop can
            // emit it directly (raw passthrough) for events that need no
            // transform. Block-scoped events are excluded at emit time
            // (index injection, issue #46). Copy the bytes — `data` is a
            // substring of lineBuf which is reused across frames.
            event.Raw = append([]byte(nil), data...)
            select {
            case ch <- event:
            case <-ctx.Done():
                slog.Warn("anthropic stream event send aborted: client canceled", "error", ctx.Err())
                return
            }
        }
        if err != nil {
            if err != io.EOF && !errors.Is(err, context.Canceled) {
                slog.Error("anthropic stream event read error", "error", err)
                select {
                case ch <- AnthropicStreamEvent{Type: "error"}:
                case <-ctx.Done():
                }
            } else {
                slog.Debug("anthropic stream event read ended", "error", err)
            }
            break
        }
    }
}

func OpenAIToAnthropic(req *ChatRequest) *AnthropicRequest {
    antReq := &AnthropicRequest{
        Model:     req.Model,
        MaxTokens: 4096,
        Stream:    req.Stream,
    }
    if req.MaxTokens != nil {
        antReq.MaxTokens = *req.MaxTokens
    }
    if req.Temperature != nil { antReq.Temperature = req.Temperature }
    if req.TopP != nil { antReq.TopP = req.TopP }
    if len(req.Stop) > 0 { antReq.StopSequences = req.Stop }

    var systemTexts []string
    var messages []AnthropicMessage
    // #583: OpenAI role:"tool" result messages have no Anthropic equivalent —
    // they must ride in a following "user" message as tool_result blocks
    // (consecutive tool messages merge into ONE user message; Anthropic
    // enforces alternating roles). Buffer them and flush before the next
    // non-tool message so transcript order is preserved.
    var pendingToolResults []AnthropicContentBlock
    flushToolResults := func() {
        if len(pendingToolResults) > 0 {
            messages = append(messages, AnthropicMessage{Role: "user", Content: pendingToolResults})
            pendingToolResults = nil
        }
    }
    for _, msg := range req.Messages {
        if msg.Role == "system" {
            systemTexts = append(systemTexts, contentToString(msg.Content))
            continue
        }
        if msg.Role == "tool" {
            pendingToolResults = append(pendingToolResults, AnthropicContentBlock{
                Type:      "tool_result",
                ToolUseID: msg.ToolCallID,
                ACContent: msg.Content,
            })
            continue
        }
        flushToolResults()
        antMsg := AnthropicMessage{
            Role:    msg.Role,
            Content: convertContentToBlocks(msg.Content),
        }
        // #583: the assistant turn's top-level OpenAI tool_calls field carries
        // the model's previous tool invocations; without them the upstream
        // model never sees its own prior actions and tool loops replan forever.
        // Parse through JSON so both wire shapes ([]any of map) and in-process
        // shapes ([]map[string]any) are handled identically.
        if msg.Role == "assistant" {
            antMsg.Content = append(antMsg.Content, openAIToolCallsToBlocks(msg.ToolCalls)...)
        }
        if len(antMsg.Content) == 0 {
            antMsg.Content = []AnthropicContentBlock{{Type: "text", Text: contentToString(msg.Content)}}
        }
        messages = append(messages, antMsg)
    }
    flushToolResults()
    antReq.Messages = messages
    if len(systemTexts) > 0 {
        antReq.System = strings.Join(systemTexts, "\n\n")
    }

    if req.Tools != nil {
        toolsRaw, ok := req.Tools.([]interface{})
        if ok {
            for _, t := range toolsRaw {
                toolMap, ok := t.(map[string]interface{})
                if !ok { continue }
                fn, ok := toolMap["function"].(map[string]interface{})
                if !ok {
                    // #811: non-function tool entries are Anthropic
                    // server-side tools (web_search_20250305,
                    // computer_20250124, text_editor_*) or provider-native
                    // types — pass them through verbatim instead of
                    // dropping silently.
                    typ, _ := toolMap["type"].(string)
                    name, _ := toolMap["name"].(string)
                    if typ == "" || name == "" {
                        slog.Warn("anthropic request conversion: dropping unrecognized tool entry (no function/type+name shape)",
                            "entry_type", typ)
                        continue
                    }
                    raw, mErr := json.Marshal(toolMap)
                    if mErr != nil {
                        slog.Warn("anthropic request conversion: server tool marshal failed, dropping", "error", mErr)
                        continue
                    }
                    extra := map[string]json.RawMessage{}
                    if uErr := json.Unmarshal(raw, &extra); uErr != nil {
                        slog.Warn("anthropic request conversion: server tool unmarshal failed, dropping", "error", uErr)
                        continue
                    }
                    antReq.Tools = append(antReq.Tools, AnthropicTool{
                        Type:  typ,
                        Name:  name,
                        Extra: extra,
                    })
                    continue
                }
                name, _ := fn["name"].(string)
                desc, _ := fn["description"].(string)
                schema, _ := fn["parameters"].(json.RawMessage)
                if schema == nil {
                    schemaBytes, _ := json.Marshal(fn["parameters"])
                    schema = schemaBytes
                }
                antReq.Tools = append(antReq.Tools, AnthropicTool{
                    Name: name, Description: desc, InputSchema: schema,
                })
            }
        }
    }
    if req.ToolChoice != nil { antReq.ToolChoice = openAIToolChoiceToAnthropic(req.ToolChoice) }
    return antReq
}

// openAIToolCallsToBlocks converts an OpenAI assistant message's top-level
// tool_calls field ([{id, type:"function", function:{name, arguments}}]) into
// Anthropic tool_use content blocks (#583). The value arrives as []any of
// map[string]any from the JSON wire, or []map[string]any / typed slices from
// in-process callers — marshal+unmarshal normalizes all shapes. Invalid or
// empty arguments become {} rather than an absent input (Anthropic requires
// input to be an object).
func openAIToolCallsToBlocks(toolCalls interface{}) []AnthropicContentBlock {
    if toolCalls == nil {
        return nil
    }
    raw, err := json.Marshal(toolCalls)
    if err != nil {
        slog.Warn("anthropic request conversion: tool_calls marshal failed, dropping blocks", "error", err)
        return nil
    }
    var calls []struct {
        ID       string `json:"id"`
        Type     string `json:"type"`
        Function struct {
            Name      string `json:"name"`
            Arguments string `json:"arguments"`
        } `json:"function"`
    }
    if err := json.Unmarshal(raw, &calls); err != nil {
        slog.Warn("anthropic request conversion: tool_calls shape unrecognized, dropping blocks", "error", err)
        return nil
    }
    var blocks []AnthropicContentBlock
    for _, c := range calls {
        input := json.RawMessage(c.Function.Arguments)
        if len(input) == 0 {
            input = json.RawMessage("{}")
        }
        blocks = append(blocks, AnthropicContentBlock{Type: "tool_use", ID: c.ID, Name: c.Function.Name, Input: input})
    }
    return blocks
}

func AnthropicToOpenAI(resp *AnthropicResponse) *ChatResponse {
    var toolCalls []interface{}
    var textContent string
    for _, block := range resp.Content {
        switch block.Type {
        case "text":
            textContent += block.Text
        case "tool_use":
            tc := map[string]interface{}{
                "id":   block.ID,
                "type": "function",
                "function": map[string]interface{}{
                    "name":      block.Name,
                    "arguments": string(block.Input),
                },
            }
            toolCalls = append(toolCalls, tc)
        }
    }
    finishReason := resp.StopReason
    switch finishReason {
    case "end_turn", "stop_sequence":
        finishReason = "stop"
    case "max_tokens":
        finishReason = "length"
    case "tool_use":
        finishReason = "tool_calls"
    }
    message := map[string]interface{}{
        "role":    resp.Role,
        "content": textContent,
    }
    if len(toolCalls) > 0 { message["tool_calls"] = toolCalls }
    return &ChatResponse{
        ID:      resp.ID,
        Object:  "chat.completion",
        Created: time.Now().Unix(),
        Model:   resp.Model,
        Choices: []ChatChoice{{
            Index:        0,
            Message:      message,
            FinishReason: finishReason,
        }},
        Usage: UsageResponse{
            // Anthropic input_tokens EXCLUDES cache_creation/cache_read, but
            // OpenAI prompt_tokens INCLUDES cached tokens — sum all three so
            // the cached_tokens <= prompt_tokens invariant holds (#430).
            PromptTokens:     resp.Usage.InputTokens + resp.Usage.CacheCreationInputTokens + resp.Usage.CacheReadInputTokens,
            CompletionTokens: resp.Usage.OutputTokens,
            TotalTokens:      resp.Usage.InputTokens + resp.Usage.CacheCreationInputTokens + resp.Usage.CacheReadInputTokens + resp.Usage.OutputTokens,
            // Map Anthropic cache_read_input_tokens onto the OpenAI-style
            // prompt_tokens_details.cached_tokens field (#421).
            PromptTokensDetails: &PromptTokensDetails{CachedTokens: resp.Usage.CacheReadInputTokens},
        },
    }
}

func AnthropicToOpenAIChatRequest(antReq *AnthropicRequest) *ChatRequest {
    chatReq := &ChatRequest{
        Model:  antReq.Model,
        Stream: antReq.Stream,
    }
    maxTokens := antReq.MaxTokens
    chatReq.MaxTokens = &maxTokens
    if antReq.Temperature != nil { chatReq.Temperature = antReq.Temperature }
    if antReq.TopP != nil { chatReq.TopP = antReq.TopP }
    if len(antReq.StopSequences) > 0 { chatReq.Stop = antReq.StopSequences }

    if antReq.System != nil {
        sysText := systemToString(antReq.System)
        if sysText != "" {
            chatReq.Messages = append(chatReq.Messages, ChatMessage{Role: "system", Content: sysText})
        }
    }

    for _, antMsg := range antReq.Messages {
        switch antMsg.Role {
        case "assistant":
            // #319: a real conversion. Anthropic assistant tool_use blocks
            // must become OpenAI tool_calls, not generic content parts — the
            // engine's chat template rejects non-OpenAI part types and drops
            // them, leaving the model blind to its own tool calls.
            var textParts []string
            var toolCalls []interface{}
            var extraBlocks []AnthropicContentBlock
            for _, b := range antMsg.Content {
                switch b.Type {
                case "text":
                    textParts = append(textParts, b.Text)
                case "thinking", "redacted_thinking":
                    // #774: extended-thinking history blocks have no OpenAI
                    // equivalent content part. Forwarding them verbatim makes
                    // OpenAI-compatible cloud backends reject the request with
                    // 400 invalid_parameter ("Invalid value: thinking"). Drop
                    // them; the response side maps reasoning_content back to
                    // thinking blocks per #329.
                    continue
                case "tool_use":
                    toolCalls = append(toolCalls, map[string]interface{}{
                        "id":   b.ID,
                        "type": "function",
                        "function": map[string]interface{}{
                            "name":      b.Name,
                            "arguments": string(b.Input),
                        },
                    })
                default:
                    extraBlocks = append(extraBlocks, b)
                }
            }
            content := interface{}(strings.Join(textParts, ""))
            if len(extraBlocks) > 0 {
                content = anthropicBlocksToContent(append(
                    []AnthropicContentBlock{{Type: "text", Text: strings.Join(textParts, "")}},
                    extraBlocks...,
                ))
            }
            msg := ChatMessage{Role: "assistant", Content: content}
            if len(toolCalls) > 0 {
                msg.ToolCalls = toolCalls
            }
            chatReq.Messages = append(chatReq.Messages, msg)
        case "user":
            // #319: Anthropic carries tool results in user-message tool_result
            // blocks; OpenAI needs one role:"tool" message per result with
            // tool_call_id, placed right after the assistant tool_calls
            // message. Remaining blocks stay in a trailing user message.
            var toolMsgs []ChatMessage
            var remaining []AnthropicContentBlock
            for _, b := range antMsg.Content {
                if b.Type == "tool_result" {
                    toolMsgs = append(toolMsgs, ChatMessage{
                        Role:       "tool",
                        ToolCallID: b.ToolUseID,
                        Content:    anthropicToolResultContent(b),
                    })
                    continue
                }
                remaining = append(remaining, b)
            }
            chatReq.Messages = append(chatReq.Messages, toolMsgs...)
            if len(remaining) > 0 {
                chatReq.Messages = append(chatReq.Messages, ChatMessage{
                    Role:    "user",
                    Content: anthropicBlocksToContent(remaining),
                })
            } else if len(toolMsgs) == 0 {
                chatReq.Messages = append(chatReq.Messages, ChatMessage{Role: "user", Content: ""})
            }
        default:
            content := anthropicBlocksToContent(antMsg.Content)
            chatReq.Messages = append(chatReq.Messages, ChatMessage{Role: antMsg.Role, Content: content})
        }
    }

    if len(antReq.Tools) > 0 {
        var tools []interface{}
        for _, t := range antReq.Tools {
            if t.Type != "" && t.Type != "function" {
                // #811: server-side tools have no OpenAI function shape;
                // emitting them as type:function with a null schema would
                // hand the upstream a broken tool.
                slog.Warn("anthropic-to-openai conversion: skipping server-side tool (no function equivalent)",
                    "tool_type", t.Type, "tool_name", t.Name)
                continue
            }
            tools = append(tools, map[string]interface{}{
                "type": "function",
                "function": map[string]interface{}{
                    "name":        t.Name,
                    "description": t.Description,
                    "parameters":  t.InputSchema,
                },
            })
        }
        chatReq.Tools = tools
    }
    if antReq.ToolChoice != nil { chatReq.ToolChoice = anthropicToolChoiceToOpenAI(antReq.ToolChoice) }
    return chatReq
}

// anthropicToolResultContent flattens a tool_result block's content into the
// string OpenAI role:"tool" messages require (#319). Text parts concatenate;
// non-text parts (images) become a placeholder so the model at least knows a
// part existed.
func anthropicToolResultContent(b AnthropicContentBlock) string {
    switch v := b.ACContent.(type) {
    case nil:
        return ""
    case string:
        return v
    case []interface{}:
        var parts []string
        for _, item := range v {
            m, ok := item.(map[string]interface{})
            if !ok {
                continue
            }
            if typ, _ := m["type"].(string); typ == "text" {
                if text, ok := m["text"].(string); ok {
                    parts = append(parts, text)
                }
            } else {
                parts = append(parts, fmt.Sprintf("[%s omitted]", typ))
            }
        }
        return strings.Join(parts, "\n")
    default:
        raw, err := json.Marshal(b.ACContent)
        if err != nil {
            return ""
        }
        return string(raw)
    }
}

// openAIToolChoiceToAnthropic maps the OpenAI tool_choice to the Anthropic
// shape. Anthropic-protocol backends reject the OpenAI string forms with a
// 400 ("expected an object, but got \"auto\" instead"), so "auto" becomes
// {"type":"auto"}, "required" becomes {"type":"any"}, "none" is dropped
// (the absence of tool_choice already means no forcing once tools are sent),
// and the named-function form becomes {"type":"tool","name":...}.
func openAIToolChoiceToAnthropic(choice interface{}) interface{} {
    switch v := choice.(type) {
    case string:
        switch v {
        case "auto":
            return map[string]interface{}{"type": "auto"}
        case "required":
            return map[string]interface{}{"type": "any"}
        default:
            // "none" and anything unknown: let the backend default apply.
            return nil
        }
    case map[string]interface{}:
        if v["type"] == "function" {
            if fn, ok := v["function"].(map[string]interface{}); ok {
                if name, ok := fn["name"].(string); ok && name != "" {
                    return map[string]interface{}{"type": "tool", "name": name}
                }
            }
        }
        return choice
    default:
        return choice
    }
}

// anthropicToolChoiceToOpenAI maps Anthropic tool_choice to the OpenAI shape
// (#319). Anthropic {"type":"any"} has no OpenAI equivalent — "required" is
// the closest; {"type":"tool","name":...} becomes the named-function form.
func anthropicToolChoiceToOpenAI(choice interface{}) interface{} {
    m, ok := choice.(map[string]interface{})
    if !ok {
        return choice
    }
    switch m["type"] {
    case "auto":
        return "auto"
    case "any":
        return "required"
    case "tool":
        name, _ := m["name"].(string)
        return map[string]interface{}{
            "type":     "function",
            "function": map[string]interface{}{"name": name},
        }
    default:
        return choice
    }
}

func anthropicBlocksToContent(blocks []AnthropicContentBlock) interface{} {
    if len(blocks) == 0 { return "" }
    if len(blocks) == 1 && blocks[0].Type == "text" { return blocks[0].Text }

    var parts []interface{}
    for _, b := range blocks {
        switch b.Type {
        case "text":
            parts = append(parts, map[string]interface{}{"type": "text", "text": b.Text})
        case "image":
            if b.Source != nil {
                parts = append(parts, map[string]interface{}{
                    "type": "image_url",
                    "image_url": map[string]interface{}{
                        "url": fmt.Sprintf("data:%s;base64,%s", b.Source.MediaType, b.Source.Data),
                    },
                })
            }
        case "tool_use":
            parts = append(parts, map[string]interface{}{
                "type": "tool_use",
                "id":   b.ID,
                "name": b.Name,
                "input": string(b.Input),
            })
        case "tool_result":
            parts = append(parts, map[string]interface{}{
                "type":       "tool_result",
                "tool_use_id": b.ToolUseID,
                "content":    b.ACContent,
                "is_error":   b.IsError,
            })
        default:
            part, _ := json.Marshal(b)
            var raw interface{}
            _ = json.Unmarshal(part, &raw)
            parts = append(parts, raw)
        }
    }
    return parts
}

func convertContentToBlocks(content interface{}) []AnthropicContentBlock {
    if content == nil { return nil }
    switch v := content.(type) {
    case string:
        if v == "" { return nil }
        return []AnthropicContentBlock{{Type: "text", Text: v}}
    case []interface{}:
        var blocks []AnthropicContentBlock
        for _, item := range v {
            m, ok := item.(map[string]interface{})
            if !ok { continue }
            typ, _ := m["type"].(string)
            switch typ {
            case "text":
                text, _ := m["text"].(string)
                blocks = append(blocks, AnthropicContentBlock{Type: "text", Text: text})
            case "image_url":
                imageURL, _ := m["image_url"].(map[string]interface{})
                url, _ := imageURL["url"].(string)
                if strings.HasPrefix(url, "data:") {
                    parts := strings.SplitN(url, ";", 2)
                    mediaType := "image/png"
                    if len(parts) > 0 { mediaType = strings.TrimPrefix(parts[0], "data:") }
                    base64Data := ""
                    if idx := strings.Index(url, ","); idx >= 0 { base64Data = url[idx+1:] }
                    blocks = append(blocks, AnthropicContentBlock{
                        Type: "image",
                        Source: &AnthropicImageSource{Type: "base64", MediaType: mediaType, Data: base64Data},
                    })
                } else {
                    blocks = append(blocks, AnthropicContentBlock{
                        Type: "image",
                        Source: &AnthropicImageSource{Type: "url", URL: url},
                    })
                }
            case "tool_use":
                id, _ := m["id"].(string)
                name, _ := m["name"].(string)
                input, _ := m["input"].(json.RawMessage)
                if input == nil {
                    inputBytes, _ := json.Marshal(m["input"])
                    input = inputBytes
                }
                blocks = append(blocks, AnthropicContentBlock{Type: "tool_use", ID: id, Name: name, Input: input})
            case "tool_result":
                toolUseID, _ := m["tool_use_id"].(string)
                blocks = append(blocks, AnthropicContentBlock{Type: "tool_result", ToolUseID: toolUseID, ACContent: m["content"]})
            }
        }
        return blocks
    default:
        b, err := json.Marshal(content)
        if err != nil { return nil }
        return []AnthropicContentBlock{{Type: "text", Text: string(b)}}
    }
}

func contentToString(content interface{}) string {
    switch v := content.(type) {
    case string:
        return v
    case []interface{}:
        var parts []string
        for _, item := range v {
            m, ok := item.(map[string]interface{})
            if !ok { continue }
            if m["type"] == "text" {
                if text, ok := m["text"].(string); ok { parts = append(parts, text) }
            }
        }
        return strings.Join(parts, "\n")
    default:
        b, _ := json.Marshal(content)
        return string(b)
    }
}

// billingHeaderPrefix mirrors fusion-mlx's _BILLING_HEADER_PREFIX
// (fusion_mlx/api/anthropic_utils.py): Claude Code ships a per-request
// x-anthropic-billing-header system block with a random cch= value. Keeping it
// in the flattened prompt would both pollute the model input and defeat
// fusion-mlx's prefix-cache stabilization, so such blocks are dropped (#293).
const billingHeaderPrefix = "x-anthropic-billing-header:"

// systemToString flattens the Anthropic system field (#293). Claude Code always
// sends system as an array of content blocks; the previous code JSON-marshaled
// the array wholesale, so the block wrappers, escaped newlines, and the random
// billing-header block ended up as literal prompt text. Mirrors the native
// Anthropic route's flattening: keep type=="text" blocks, join with blank
// lines, drop blocks starting with x-anthropic-billing-header:.
func systemToString(system interface{}) string {
    switch v := system.(type) {
    case string:
        return v
    case []interface{}:
        var parts []string
        for _, item := range v {
            m, ok := item.(map[string]interface{})
            if !ok { continue }
            if m["type"] != "text" { continue }
            text, ok := m["text"].(string)
            if !ok { continue }
            if strings.HasPrefix(text, billingHeaderPrefix) { continue }
            parts = append(parts, text)
        }
        return strings.Join(parts, "\n\n")
    default:
        b, _ := json.Marshal(system)
        return string(b)
    }
}
