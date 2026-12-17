package adapter

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

// MessagesProvider is implemented by backends that expose a native Anthropic
// Messages API passthrough (issue #40). The /v1/messages server handler
// dispatches to this interface when present so bedrock / vertex / foundry can
// forward signed requests without an OpenAI round-trip, preserving Anthropic
// SSE events, error status/headers, and request-id for fusion-code's error
// bridge (isApiErrorLike).
type MessagesProvider interface {
	Messages(ctx context.Context, req *AnthropicRequest) (*AnthropicResponse, error)
	StreamMessages(ctx context.Context, req *AnthropicRequest) (<-chan AnthropicStreamEvent, error)
}

// MessagesHTTPError preserves the upstream HTTP status code and request-id so
// the /v1/messages handler can surface them verbatim to fusion-code instead of
// collapsing every failure into 502. Implements the error interface.
type MessagesHTTPError struct {
	StatusCode int
	RequestID  string
	Body       string
}

func (e *MessagesHTTPError) Error() string {
	if e.RequestID != "" {
		return fmt.Sprintf("upstream status %d (request-id %s): %s", e.StatusCode, e.RequestID, e.Body)
	}
	return fmt.Sprintf("upstream status %d: %s", e.StatusCode, e.Body)
}

// extractUpstreamError reads a non-2xx response body and request-id header
// into a *MessagesHTTPError. Callers must still close resp.Body.
//
// B17 (audit): the read is capped at 1 MiB and the error string truncated —
// the old unbounded 10 MiB read let a hostile upstream pin 10 MiB per request and
// put the whole body into logs. Read errors are logged, not swallowed.
func extractUpstreamError(resp *http.Response) *MessagesHTTPError {
	reqID := resp.Header.Get("x-request-id")
	if reqID == "" {
		reqID = resp.Header.Get("request-id")
	}
	body := ""
	if resp.Body != nil {
		buf, err := readBodyCap(resp.Body, 1<<20)
		if err != nil {
			slog.Warn("signed provider: upstream error body read failed", "status", resp.StatusCode, "error", err)
		}
		body = TruncateForError(buf)
	}
	return &MessagesHTTPError{StatusCode: resp.StatusCode, RequestID: reqID, Body: body}
}

// readBodyCap reads up to cap bytes from r; err reports a read failure
// (io.EOF is success). Returns the bytes read so far on error.
func readBodyCap(r io.Reader, capBytes int) ([]byte, error) {
	buf := make([]byte, 0, 4096)
	tmp := make([]byte, 4096)
	var readErr error
	for {
		n, err := r.Read(tmp)
		if n > 0 {
			buf = append(buf, tmp[:n]...)
			if len(buf) >= capBytes {
				break
			}
		}
		if err != nil {
			if err != io.EOF {
				readErr = err
			}
			break
		}
	}
	return buf, readErr
}

// parseAnthropicEventStreamRaw parses a native Anthropic SSE stream (used by
// vertex / foundry, which forward upstream SSE verbatim) into
// AnthropicStreamEvent values. Mirrors parseAnthropicStreamEvents
// but is a package-level func so the cloud-signed providers can share it.
// 1 MiB/line cap matches the SSE hardening convention.
//
// A6 (audit): sends block on a full channel until ctx is done — the old
// non-blocking default:return silently truncated the stream (no error, no
// finish frame) the moment the consumer fell behind, and a full-buffer drop
// could discard the message_delta/stop terminal so the client never saw the
// stream end.
func parseAnthropicEventStreamRaw(ctx context.Context, body io.Reader, ch chan<- AnthropicStreamEvent) {
	buf := make([]byte, 4096)
	var lineBuf []byte
	const maxLineSize = 1 << 20
	for {
		n, err := body.Read(buf)
		if n > 0 {
			lineBuf = append(lineBuf, buf[:n]...)
			if len(lineBuf) > maxLineSize {
				// B6/RR12: returning (not lineBuf=nil) closes the channel — the
				// client observes truncation rather than the parser silently
				// discarding buffered bytes and regaining sync mid-JSON. The old
				// lineBuf=nil kept reading from an arbitrary byte offset,
				// producing half-JSON "data:" lines forever with no resync
				// marker (SSE has no length framing) — the stream never
				// terminated, the client just spun with no valid content.
				slog.Error("anthropic event stream line exceeded max size, closing stream", "size", len(lineBuf), "max", maxLineSize)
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
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			data := strings.TrimPrefix(line, "data: ")
			if data == "[DONE]" {
				return
			}
			var event AnthropicStreamEvent
			if err := json.Unmarshal([]byte(data), &event); err != nil {
				slog.Warn("anthropic event stream unmarshal error", "error", err)
				continue
			}
			// A6: blocking send — wait for the consumer or ctx cancel.
			select {
			case ch <- event:
			case <-ctx.Done():
				slog.Debug("anthropic event stream canceled under backpressure", "error", ctx.Err())
				return
			}
		}
		if err != nil {
			if err != io.EOF {
				slog.Error("anthropic event stream read error", "error", err)
			}
			break
		}
	}
}

// anthropicEventsToChunks relays AnthropicStreamEvent values (from
// StreamMessages) into OpenAI-shaped StreamChunk values so the providers'
// StreamChat satisfies the OpenAI /v1/chat/completions streaming path. Mirrors
// the conversion in AnthropicProvider.parseAnthropicSSE.
//
// A6 (audit): all sends block until the consumer takes the chunk or ctx is
// done. The old non-blocking default: branches silently dropped chunks —
// worst on the message_delta case where the finish_reason/usage terminal
// vanished and the client stream never ended.
func anthropicEventsToChunks(ctx context.Context, evCh <-chan AnthropicStreamEvent, ch chan<- StreamChunk, model string) {
	var outputTokens int
	var msgID string
	for event := range evCh {
		switch event.Type {
		case "message_start":
			if event.Message != nil {
				msgID = event.Message.ID
				outputTokens = event.Message.Usage.OutputTokens
			}
		case "content_block_delta":
			var delta struct {
				Type string `json:"type"`
				Text string `json:"text,omitempty"`
			}
			if err := json.Unmarshal(event.Delta, &delta); err == nil && delta.Type == "text_delta" {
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
				if !sendChunk(ctx, ch, chunk) {
					return
				}
			}
		case "message_delta":
			if event.Usage != nil {
				outputTokens = event.Usage.OutputTokens
			}
			stopReason := event.StopReason
			if stopReason == "end_turn" {
				stopReason = "stop"
			}
			if stopReason == "" {
				stopReason = "stop"
			}
			fr := stopReason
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
					PromptTokens:     0,
					CompletionTokens: outputTokens,
					TotalTokens:      outputTokens,
				},
			}
			if !sendChunk(ctx, ch, chunk) {
				return
			}
		case "message_stop":
			return
		}
	}
}

// sendChunk blocks until the chunk is delivered or the ctx is canceled.
// Returns false when the relay must stop (ctx done). A6: replaces the
// non-blocking default: sends that silently truncated signed-provider streams
// under backpressure.
func sendChunk(ctx context.Context, ch chan<- StreamChunk, chunk StreamChunk) bool {
	select {
	case ch <- chunk:
		return true
	case <-ctx.Done():
		slog.Debug("signed provider stream relay canceled under backpressure", "error", ctx.Err())
		return false
	}
}

// b64Decode is a thin wrapper around stdlib base64 used by the Bedrock
// event-stream parser for {"bytes": "<base64>"} frames.
func b64Decode(s string) ([]byte, error) {
	return base64.StdEncoding.DecodeString(s)
}

// AggregateAnthropicStreamEvents consumes a native Anthropic SSE event stream
// (from MessagesProvider.StreamMessages) and reconstructs a single non-stream
// AnthropicResponse. Used by the /v1/messages non-stream path to internally
// stream against reasoning upstreams (e.g. glm5.2 via LiteLLM) that withhold
// response headers until full generation completes — streaming yields a 2s
// TTFB so the gateway no longer blocks on the upstream header and trips
// Client.Timeout exceeded / client-cancel 502s. Handles text, thinking
// (thinking_delta + signature_delta), and tool_use (input_json_delta) blocks.
func AggregateAnthropicStreamEvents(ctx context.Context, evCh <-chan AnthropicStreamEvent, idleTimeout time.Duration) (*AnthropicResponse, error) {
	resp := &AnthropicResponse{
		Type:  "message",
		Role:  "assistant",
		Usage: AnthropicUsage{},
	}
	var blocks []AnthropicContentBlock
	var inputBufs map[int][]byte
	flushBlock := func(idx int, blk AnthropicContentBlock) {
		for i := len(blocks); i <= idx; i++ {
			blocks = append(blocks, AnthropicContentBlock{})
		}
		if blk.Type == "tool_use" && len(inputBufs[idx]) > 0 {
			blk.Input = inputBufs[idx]
		}
		blocks[idx] = blk
	}
	inputBufs = make(map[int][]byte)

	var idleTimer *time.Timer
	var idleC <-chan time.Time
	if idleTimeout > 0 {
		idleTimer = time.NewTimer(idleTimeout)
		defer idleTimer.Stop()
		idleC = idleTimer.C
	}
	resetIdle := func() {
		if idleTimer != nil {
			if !idleTimer.Stop() {
				select {
				case <-idleTimer.C:
				default:
				}
			}
			idleTimer.Reset(idleTimeout)
		}
	}

	for {
		select {
		case ev, ok := <-evCh:
			if !ok {
				goto done
			}
			resetIdle()
			switch ev.Type {
		case "message_start":
			if ev.Message != nil {
				resp.ID = ev.Message.ID
				resp.Model = ev.Message.Model
				resp.Role = ev.Message.Role
				if ev.Message.Role == "" {
					resp.Role = "assistant"
				}
				resp.Usage.InputTokens = ev.Message.Usage.InputTokens
				resp.Usage.OutputTokens = ev.Message.Usage.OutputTokens
				resp.Usage.CacheCreationInputTokens = ev.Message.Usage.CacheCreationInputTokens
				resp.Usage.CacheReadInputTokens = ev.Message.Usage.CacheReadInputTokens
			}
		case "content_block_start":
			if ev.ContentBlock == nil {
				continue
			}
			idx := ev.Index
			blk := *ev.ContentBlock
			if blk.Type == "tool_use" {
				inputBufs[idx] = []byte{}
			}
			flushBlock(idx, blk)
		case "content_block_delta":
			idx := ev.Index
			if idx >= len(blocks) {
				slog.Warn("anthropic aggregate delta before block_start", "index", idx)
				continue
			}
			var delta struct {
				Type      string `json:"type"`
				Text      string `json:"text,omitempty"`
				Thinking  string `json:"thinking,omitempty"`
				Signature string `json:"signature,omitempty"`
				Partial   json.RawMessage `json:"partial_json,omitempty"`
			}
			if err := json.Unmarshal(ev.Delta, &delta); err != nil {
				slog.Warn("anthropic aggregate delta unmarshal error", "error", err)
				continue
			}
			switch delta.Type {
			case "text_delta":
				blocks[idx].Text += delta.Text
			case "thinking_delta":
				blocks[idx].Thinking += delta.Thinking
			case "signature_delta":
				blocks[idx].Signature += delta.Signature
			case "input_json_delta":
				if len(delta.Partial) > 0 {
					var frag string
					if err := json.Unmarshal(delta.Partial, &frag); err == nil {
						inputBufs[idx] = append(inputBufs[idx], frag...)
					} else {
						inputBufs[idx] = append(inputBufs[idx], delta.Partial...)
					}
				}
			}
		case "content_block_stop":
			// Flush accumulated tool_use partial_json into the block's Input.
			if buf, ok := inputBufs[ev.Index]; ok && len(buf) > 0 && ev.Index < len(blocks) {
				blocks[ev.Index].Input = buf
			}
		case "message_delta":
			if ev.Usage != nil {
				resp.Usage.OutputTokens = ev.Usage.OutputTokens
				// Some Anthropic-compatible upstreams (e.g. glm-5 proxy)
				// report input_tokens=0 in message_start and the real count
				// only in message_delta — take it when positive so the
				// non-stream log path records real input (#430 live finding).
				if ev.Usage.InputTokens > 0 {
					resp.Usage.InputTokens = ev.Usage.InputTokens
				}
				if ev.Usage.CacheCreationInputTokens > 0 {
					resp.Usage.CacheCreationInputTokens = ev.Usage.CacheCreationInputTokens
				}
				if ev.Usage.CacheReadInputTokens > 0 {
					resp.Usage.CacheReadInputTokens = ev.Usage.CacheReadInputTokens
				}
			}
			if ev.StopReason != "" {
				resp.StopReason = ev.StopReason
			}
			if len(ev.Delta) > 0 {
				var delta struct {
					StopReason   string  `json:"stop_reason"`
					StopSequence *string `json:"stop_sequence"`
				}
				if err := json.Unmarshal(ev.Delta, &delta); err != nil {
					slog.Warn("anthropic aggregate message_delta unmarshal error", "error", err)
				} else {
					if delta.StopReason != "" {
						resp.StopReason = delta.StopReason
					}
					if delta.StopSequence != nil {
						resp.StopSequence = delta.StopSequence
					}
				}
			}
			if ev.StopSequence != nil {
				resp.StopSequence = ev.StopSequence
			}
		case "message_stop":
			resp.Content = blocks
			resp.UpstreamMessageStop = true
			return resp, nil
		case "error":
			var errBody struct {
				Error struct {
					Type    string `json:"type"`
					Message string `json:"message"`
				} `json:"error"`
			}
			msg := "upstream stream error"
			if err := json.Unmarshal(ev.Delta, &errBody); err == nil && errBody.Error.Message != "" {
				msg = errBody.Error.Message
			}
			slog.Error("anthropic aggregate stream error event", "message", msg)
			return nil, fmt.Errorf("anthropic stream error: %s", msg)
		}
		case <-idleC:
			slog.Warn("anthropic aggregate stream idle watchdog tripped", "idle", idleTimeout)
			return nil, fmt.Errorf("anthropic aggregate stream idle: %w", context.Canceled)
		case <-ctx.Done():
			slog.Warn("anthropic aggregate stream ctx canceled", "error", ctx.Err())
			return nil, fmt.Errorf("anthropic aggregate stream canceled: %w", ctx.Err())
		}
	}

done:
	resp.Content = blocks
	if resp.StopReason == "" {
		resp.StopReason = "end_turn"
		slog.Warn("anthropic aggregate stream ended without stop_reason, defaulting end_turn")
	}
	return resp, nil
}
