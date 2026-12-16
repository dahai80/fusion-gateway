package adapter

import (
    "context"
    "encoding/json"
    "log/slog"
    "sync"

    "github.com/fusion-gateway/fusion-gateway/internal/observability"
    "github.com/fusion-gateway/fusion-gateway/internal/safego"
)

// CloudOutcomeRecorder (G1) receives one call per cloud request outcome so
// the router's CloudStrategy can arm/clear per-deployment cooldowns.
// Implemented by router.CloudStrategy; wired once at server startup.
type CloudOutcomeRecorder interface {
    RecordOutcome(backend string, ok bool)
}

type cloudRouteOutcomeRecorder interface {
    RecordRouteOutcome(backend, model string, ok bool)
}

var cloudOutcomeMu sync.RWMutex
var cloudOutcomeRecorder CloudOutcomeRecorder

// SetCloudOutcomeRecorder wires the recorder; nil clears it. Called from
// server.New before serving — requests before that simply record nothing.
func SetCloudOutcomeRecorder(r CloudOutcomeRecorder) {
    cloudOutcomeMu.Lock()
    cloudOutcomeRecorder = r
    cloudOutcomeMu.Unlock()
}

func recordCloudRouteOutcome(backend, model string, ok bool) {
    cloudOutcomeMu.RLock()
    r := cloudOutcomeRecorder
    cloudOutcomeMu.RUnlock()
    if routeRecorder, supported := r.(cloudRouteOutcomeRecorder); supported && backend != "" && model != "" {
        routeRecorder.RecordRouteOutcome(backend, model, ok)
    }
}

func recordCloudOutcome(backend string, ok bool) {
    cloudOutcomeMu.RLock()
    r := cloudOutcomeRecorder
    cloudOutcomeMu.RUnlock()
    if r != nil && backend != "" {
        r.RecordOutcome(backend, ok)
    }
}

type cloudTrackingProvider struct {
    inner Provider
}

func WrapCloudTracking(p Provider) Provider {
    if messages, ok := p.(MessagesProvider); ok {
        return &cloudTrackingMessagesProvider{cloudTrackingProvider: cloudTrackingProvider{inner: p}, messages: messages}
    }
    return &cloudTrackingProvider{inner: p}
}

type cloudTrackingMessagesProvider struct {
    cloudTrackingProvider
    messages MessagesProvider
}

// Unwrap exposes the underlying provider for decorators or consumers that
// inspect the real provider type. Native MessagesProvider traffic is forwarded
// by cloudTrackingMessagesProvider itself so it remains tracked.
func (c *cloudTrackingProvider) Unwrap() Provider {
    return c.inner
}

func (c *cloudTrackingProvider) Name() string {
    return c.inner.Name()
}

func (c *cloudTrackingProvider) HealthCheck(ctx context.Context) error {
    return c.inner.HealthCheck(ctx)
}

func (c *cloudTrackingProvider) ListModels(ctx context.Context) ([]ModelInfo, error) {
    return c.inner.ListModels(ctx)
}

func routeHealthModel(req *ChatRequest) string {
    if req.RouteHealthModel != "" {
        return req.RouteHealthModel
    }
    return req.Model
}

func (c *cloudTrackingProvider) Chat(ctx context.Context, req *ChatRequest) (*ChatResponse, error) {
    observability.IncrCloudInFlight()
    resp, err := c.inner.Chat(ctx, req)
    observability.DecrCloudInFlight()
    recordCloudOutcome(c.inner.Name(), err == nil)
    recordCloudRouteOutcome(c.inner.Name(), routeHealthModel(req), err == nil && chatResponseHasContent(resp) && ctx.Err() == nil)
    return resp, err
}

func (c *cloudTrackingProvider) Embedding(ctx context.Context, req *EmbeddingRequest) (*EmbeddingResponse, error) {
    observability.IncrCloudInFlight()
    resp, err := c.inner.Embedding(ctx, req)
    observability.DecrCloudInFlight()
    recordCloudOutcome(c.inner.Name(), err == nil)
    return resp, err
}

func (c *cloudTrackingProvider) Rerank(ctx context.Context, req *RerankRequest) (*RerankResponse, error) {
    observability.IncrCloudInFlight()
    resp, err := c.inner.Rerank(ctx, req)
    observability.DecrCloudInFlight()
    recordCloudOutcome(c.inner.Name(), err == nil)
    return resp, err
}

// StreamChat records setup failures immediately. Route health waits for a
// content-bearing finished stream: an opened-but-empty stream is the #857
// empty-reply failure, not evidence that this backend/model pair is healthy.
func (c *cloudTrackingProvider) StreamChat(ctx context.Context, req *ChatRequest) (<-chan StreamChunk, error) {
    observability.IncrCloudInFlight()
    ch, err := c.inner.StreamChat(ctx, req)
    if err != nil {
        observability.DecrCloudInFlight()
        recordCloudOutcome(c.inner.Name(), false)
        recordCloudRouteOutcome(c.inner.Name(), routeHealthModel(req), false)
        return nil, err
    }
    recordCloudOutcome(c.inner.Name(), true)
    return wrapCloudInFlightStream(ctx, ch, func(ok bool) {
        recordCloudRouteOutcome(c.inner.Name(), routeHealthModel(req), ok)
    }), nil
}

func nativeRouteHealthModel(req *AnthropicRequest) string {
    if req.RouteHealthModel != "" {
        return req.RouteHealthModel
    }
    return req.Model
}

func anthropicResponseHasContent(resp *AnthropicResponse) bool {
    if resp == nil || !nativeTerminalRouteFinish(resp.StopReason) {
        return false
    }
    for _, block := range resp.Content {
        if block.Type == "text" && block.Text != "" {
            return true
        }
        if block.Type == "tool_use" {
            return true
        }
    }
    return false
}

func (c *cloudTrackingMessagesProvider) Messages(ctx context.Context, req *AnthropicRequest) (*AnthropicResponse, error) {
    observability.IncrCloudInFlight()
    resp, err := c.messages.Messages(ctx, req)
    observability.DecrCloudInFlight()
    recordCloudOutcome(c.inner.Name(), err == nil)
    recordCloudRouteOutcome(c.inner.Name(), nativeRouteHealthModel(req), err == nil && anthropicResponseHasContent(resp) && ctx.Err() == nil)
    return resp, err
}

func (c *cloudTrackingMessagesProvider) StreamMessages(ctx context.Context, req *AnthropicRequest) (<-chan AnthropicStreamEvent, error) {
    observability.IncrCloudInFlight()
    ch, err := c.messages.StreamMessages(ctx, req)
    if err != nil {
        observability.DecrCloudInFlight()
        recordCloudOutcome(c.inner.Name(), false)
        recordCloudRouteOutcome(c.inner.Name(), nativeRouteHealthModel(req), false)
        return nil, err
    }
    recordCloudOutcome(c.inner.Name(), true)
    return wrapNativeRouteHealth(ctx, ch, c.inner.Name(), nativeRouteHealthModel(req)), nil
}

func wrapNativeRouteHealth(ctx context.Context, ch <-chan AnthropicStreamEvent, backend, model string) <-chan AnthropicStreamEvent {
    out := make(chan AnthropicStreamEvent, cap(ch))
    safego.Go("cloud_messages_inflight_wrap", func() {
        defer close(out)
        defer observability.DecrCloudInFlight()
        hasContent := false
        finished := false
        failed := false
        sawMessageStop := false
        defer func() {
            recordCloudRouteOutcome(backend, model, hasContent && finished && sawMessageStop && !failed && ctx.Err() == nil)
        }()
        for event := range ch {
            switch event.Type {
            case "error":
                failed = true
            case "content_block_start":
                if event.ContentBlock != nil && event.ContentBlock.Type == "tool_use" {
                    hasContent = true
                }
            case "content_block_delta":
                var delta struct {
                    Type string `json:"type"`
                    Text string `json:"text"`
                    Thinking string `json:"thinking"`
                    PartialJSON string `json:"partial_json"`
                }
                if err := json.Unmarshal(event.Delta, &delta); err != nil {
                    failed = true
                } else if delta.Type == "text_delta" && delta.Text != "" || delta.Type == "thinking_delta" && delta.Thinking != "" || delta.Type == "input_json_delta" && delta.PartialJSON != "" {
                    hasContent = true
                }
            case "message_delta":
                if event.StopReason != "" {
                    finished = nativeTerminalRouteFinish(event.StopReason)
                }
                if event.Delta != nil {
                    var delta struct {
                        StopReason string `json:"stop_reason"`
                    }
                    if err := json.Unmarshal(event.Delta, &delta); err != nil {
                        failed = true
                    } else if delta.StopReason != "" {
                        finished = nativeTerminalRouteFinish(delta.StopReason)
                    }
                }
            case "message_stop":
                sawMessageStop = true
            }
            select {
            case out <- event:
            case <-ctx.Done():
                slog.Debug("cloud messages in-flight stream forwarder stopped, consumer gone", "error", ctx.Err())
                return
            }
        }
    })
    return out
}

func chatResponseHasContent(resp *ChatResponse) bool {
    if resp == nil {
        return false
    }
    for _, choice := range resp.Choices {
        if terminalRouteFinish(choice.FinishReason) && choiceHasContent(choice.Message) {
            return true
        }
    }
    return false
}

func nativeTerminalRouteFinish(reason string) bool {
    return reason == "end_turn" || reason == "stop_sequence" || reason == "tool_use"
}

func terminalRouteFinish(reason string) bool {
    return reason == "stop" || reason == "tool_calls" || reason == "end_turn" || reason == "stop_sequence"
}

func choiceHasContent(payload any) bool {
    switch value := payload.(type) {
    case map[string]any:
        if content, present := value["content"]; present && content != nil && content != "" {
            switch blocks := content.(type) {
            case []any:
                if len(blocks) > 0 {
                    return true
                }
            default:
                return true
            }
        }
        if calls, present := value["tool_calls"]; present && calls != nil {
            if values, ok := calls.([]any); ok {
                return len(values) > 0
            }
            return true
        }
    case map[string]string:
        return value["content"] != "" || value["tool_calls"] != ""
    }
    return false
}

// wrapCloudInFlightStream forwards chunks unchanged and records route health
// only after content and an accepted terminal finish on the same choice.
func wrapCloudInFlightStream(ctx context.Context, ch <-chan StreamChunk, outcome func(bool)) <-chan StreamChunk {
    out := make(chan StreamChunk, cap(ch))
    safego.Go("cloud_inflight_wrap", func() {
        defer close(out)
        defer observability.DecrCloudInFlight()
        hasContent := make(map[int]bool)
        finished := make(map[int]bool)
        failed := false
        defer func() {
            healthy := false
            for index := range hasContent {
                if hasContent[index] && finished[index] {
                    healthy = true
                    break
                }
            }
            outcome(healthy && !failed && ctx.Err() == nil)
        }()
        for chunk := range ch {
            failed = failed || len(chunk.Error) > 0
            for _, choice := range chunk.Choices {
                if choice.FinishReason != nil {
                    finished[choice.Index] = terminalRouteFinish(*choice.FinishReason)
                }
                if choiceHasContent(choice.Delta) {
                    hasContent[choice.Index] = true
                }
            }
            select {
            case out <- chunk:
            case <-ctx.Done():
                slog.Debug("cloud in-flight stream forwarder stopped, consumer gone", "error", ctx.Err())
                return
            }
        }
    })
    return out
}
