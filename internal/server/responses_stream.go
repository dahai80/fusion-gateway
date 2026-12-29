package server

// #957 response-side translation: chat-pipeline output (JSON body or chat
// SSE) converted to the Responses wire format inside a wrapping
// http.ResponseWriter, so the chat handler is unaware of the endpoint.

import (
    "bytes"
    "encoding/json"
    "fmt"
    "log/slog"
    "net/http"
    "strings"
    "time"
)

// responsesOutputItem is one element of a Responses response.output array.
type responsesOutputItem struct {
    Type     string                   `json:"type"`
    ID       string                   `json:"id"`
    Role     string                   `json:"role,omitempty"`
    Status   string                   `json:"status,omitempty"`
    Content  []responsesOutputContent `json:"content,omitempty"`
    CallID   string                   `json:"call_id,omitempty"`
    Name     string                   `json:"name,omitempty"`
    Arguments string                  `json:"arguments,omitempty"`
}

// responsesOutputContent is an output_text content part.
type responsesOutputContent struct {
    Type string `json:"type"`
    Text string `json:"text"`
}

// responsesUsage maps chat usage onto the Responses usage shape.
type responsesUsage struct {
    InputTokens  int `json:"input_tokens"`
    OutputTokens int `json:"output_tokens"`
    TotalTokens  int `json:"total_tokens"`
}

// responsesEnvelope is the top-level response object (non-stream and the
// response.created / response.completed events share the shape).
type responsesEnvelope struct {
    ID            string                `json:"id"`
    Object        string                `json:"object"`
    CreatedAt     int64                 `json:"created_at"`
    Status        string                `json:"status"`
    Model         string                `json:"model"`
    Output        []responsesOutputItem `json:"output"`
    Usage         *responsesUsage       `json:"usage,omitempty"`
    IncompleteDetails *map[string]string `json:"incomplete_details,omitempty"`
    Error         json.RawMessage       `json:"error,omitempty"`
}

// --- non-stream capture writer ---

// responsesCaptureWriter buffers a non-stream chat JSON response and
// converts it to the Responses envelope after the handler returns. Errors
// (any non-200 status) pass through byte-for-byte — gateway enforcement
// error shapes are the contract for both endpoints.
type responsesCaptureWriter struct {
    header http.Header
    code   int
    buf    bytes.Buffer
    wrote  bool
    real   http.ResponseWriter
}

func newResponsesCaptureWriter(real http.ResponseWriter) *responsesCaptureWriter {
    return &responsesCaptureWriter{header: http.Header{}, code: http.StatusOK, real: real}
}

func (c *responsesCaptureWriter) Header() http.Header { return c.header }

func (c *responsesCaptureWriter) WriteHeader(code int) {
    if c.wrote {
        return
    }
    c.wrote = true
    c.code = code
}

func (c *responsesCaptureWriter) Write(p []byte) (int, error) {
    if !c.wrote {
        c.wrote = true
    }
    return c.buf.Write(p)
}

func (c *responsesCaptureWriter) flushTranslated() {
    dst := c.real
    for k, vs := range c.header {
        for _, v := range vs {
            dst.Header().Add(k, v)
        }
    }
    if c.code != http.StatusOK {
        dst.WriteHeader(c.code)
        dst.Write(c.buf.Bytes())
        return
    }
    translated, err := translateChatResponseJSON(c.buf.Bytes())
    if err != nil {
        slog.Error("responses non-stream translation failed; returning raw chat body", "error", err)
        dst.Header().Set("X-Fusion-Responses-Translate", "passthrough")
        dst.WriteHeader(c.code)
        dst.Write(c.buf.Bytes())
        return
    }
    dst.Header().Set("Content-Type", "application/json")
    dst.WriteHeader(c.code)
    dst.Write(translated)
}

// translateChatResponseJSON converts a chat completions JSON body to a
// Responses envelope.
func translateChatResponseJSON(body []byte) ([]byte, error) {
    var chat struct {
        ID      string `json:"id"`
        Created int64  `json:"created"`
        Model   string `json:"model"`
        Choices []struct {
            Message struct {
                Role      string          `json:"role"`
                Content   json.RawMessage `json:"content"`
                ToolCalls []struct {
                    ID       string `json:"id"`
                    Type     string `json:"type"`
                    Function struct {
                        Name      string `json:"name"`
                        Arguments string `json:"arguments"`
                    } `json:"function"`
                } `json:"tool_calls"`
            } `json:"message"`
            FinishReason string `json:"finish_reason"`
        } `json:"choices"`
        Usage *struct {
            PromptTokens     int `json:"prompt_tokens"`
            CompletionTokens int `json:"completion_tokens"`
            TotalTokens      int `json:"total_tokens"`
        } `json:"usage"`
        Error json.RawMessage `json:"error"`
    }
    if err := json.Unmarshal(body, &chat); err != nil {
        return nil, fmt.Errorf("chat body decode: %w", err)
    }
    if len(chat.Error) > 0 {
        // Upstream/gateway error inside a 200 — surface verbatim.
        return body, nil
    }

    id := chat.ID
    if id == "" {
        id = fmt.Sprintf("resp_%d", time.Now().UnixNano())
    }
    env := responsesEnvelope{
        ID: id, Object: "response",
        CreatedAt: chat.Created, Status: "completed", Model: chat.Model,
    }
    for _, ch := range chat.Choices {
        var text string
        if len(ch.Message.Content) > 0 {
            var s string
            if json.Unmarshal(ch.Message.Content, &s) == nil {
                text = s
            } else {
                text = string(ch.Message.Content)
            }
        }
        if text != "" {
            env.Output = append(env.Output, responsesOutputItem{
                Type: "message", ID: "msg_" + id, Role: "assistant", Status: "completed",
                Content: []responsesOutputContent{{Type: "output_text", Text: text}},
            })
        }
        for _, tc := range ch.Message.ToolCalls {
            env.Output = append(env.Output, responsesOutputItem{
                Type: "function_call", ID: "fc_" + tc.ID, Status: "completed",
                CallID: tc.ID, Name: tc.Function.Name, Arguments: tc.Function.Arguments,
            })
        }
    }
    if env.Output == nil {
        env.Output = []responsesOutputItem{}
    }
    if chat.Usage != nil {
        env.Usage = &responsesUsage{
            InputTokens: chat.Usage.PromptTokens, OutputTokens: chat.Usage.CompletionTokens,
            TotalTokens: chat.Usage.TotalTokens,
        }
    }
    return json.Marshal(env)
}

// --- stream translator ---

// responsesStreamTranslator rewrites a chat completions SSE stream into the
// Responses event protocol. Chat chunks arrive as `data: {...}` frames
// (buffered until blank-line terminated); each is mapped to Responses
// events. [DONE] triggers response.completed with the accumulated output.
type responsesStreamTranslator struct {
    header    http.Header
    real      http.ResponseWriter
    buf       bytes.Buffer
    started   bool
    finished  bool
    respID    string
    model     string
    createdAt int64
    text      strings.Builder
    textOpen  bool
    textEmitted bool
    fcNames   map[int]string
    fcArgs    map[int]*strings.Builder
    fcOpen    map[int]bool
    fcIDs     map[int]string
    usage     *responsesUsage
    outIdx    int
}

func newResponsesStreamTranslator(real http.ResponseWriter) *responsesStreamTranslator {
    return &responsesStreamTranslator{
        header: http.Header{}, real: real,
        createdAt: time.Now().Unix(),
        fcNames: map[int]string{}, fcArgs: map[int]*strings.Builder{},
        fcOpen: map[int]bool{}, fcIDs: map[int]string{},
    }
}

func (t *responsesStreamTranslator) Header() http.Header { return t.header }

func (t *responsesStreamTranslator) WriteHeader(code int) {
    t.real.WriteHeader(code)
}

// Write accepts raw handler bytes; SSE frames are buffered on \n\n
// boundaries and translated. Non-SSE writes (error JSON on a stream
// request) pass through untouched.
func (t *responsesStreamTranslator) Write(p []byte) (int, error) {
    if !t.started {
        // First write decides the mode: SSE translates, anything else
        // passes through (auth/routing errors arrive as plain JSON).
        ct := t.header.Get("Content-Type")
        t.started = true
        if !strings.Contains(ct, "text/event-stream") {
            t.real.Header().Set("Content-Type", ct)
            _, err := t.real.Write(p)
            t.finished = true
            return len(p), err
        }
        for k, vs := range t.header {
            for _, v := range vs {
                t.real.Header().Add(k, v)
            }
        }
    }
    if t.finished {
        return len(p), nil
    }
    t.buf.Write(p)
    for {
        frame, rest, ok := bytes.Cut(t.buf.Bytes(), []byte("\n\n"))
        if !ok {
            // Keep at most the tail; drop nothing.
            return len(p), nil
        }
        t.buf.Reset()
        t.buf.Write(rest)
        t.translateFrame(string(frame))
    }
}

// Flush passes through to the real writer (the chat stream flushes per event).
func (t *responsesStreamTranslator) Flush() {
    if f, ok := t.real.(http.Flusher); ok {
        f.Flush()
    }
}

// translateFrame converts one buffered SSE frame. A frame may hold one
// `data:` line; malformed/empty frames pass through untouched.
func (t *responsesStreamTranslator) translateFrame(frame string) {
    line := strings.TrimSpace(frame)
    if line == "" {
        return
    }
    payload, ok := strings.CutPrefix(line, "data:")
    if !ok {
        // event:/id:/comment lines from upstream — drop, we emit our own.
        return
    }
    payload = strings.TrimSpace(payload)
    if payload == "[DONE]" {
        t.emitCompleted()
        return
    }
    var chunk struct {
        ID      string `json:"id"`
        Model   string `json:"model"`
        Choices []struct {
            Delta struct {
                Role      string `json:"role"`
                Content   string `json:"content"`
                ToolCalls []struct {
                    Index    int    `json:"index"`
                    ID       string `json:"id"`
                    Function struct {
                        Name      string `json:"name"`
                        Arguments string `json:"arguments"`
                    } `json:"function"`
                } `json:"tool_calls"`
            } `json:"delta"`
            FinishReason *string `json:"finish_reason"`
        } `json:"choices"`
        Usage *struct {
            PromptTokens     int `json:"prompt_tokens"`
            CompletionTokens int `json:"completion_tokens"`
            TotalTokens      int `json:"total_tokens"`
        } `json:"usage"`
    }
    if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
        slog.Warn("responses stream translator: undecodable chunk passed through", "error", err)
        t.writeEvent("response.output_text.delta", map[string]interface{}{
            "type": "response.output_text.delta", "delta": payload,
        })
        return
    }
    if chunk.ID != "" && t.respID == "" {
        t.respID = chunk.ID
        t.model = chunk.Model
        t.emitCreated()
    }
    for _, ch := range chunk.Choices {
        if ch.Delta.Role == "assistant" && !t.textOpen && len(ch.Delta.ToolCalls) == 0 {
            // Role-only first chunk: the item.added pair goes out on the
            // first real delta below.
        }
        if ch.Delta.Content != "" {
            t.openTextItem()
            t.writeEvent("response.output_text.delta", map[string]interface{}{
                "type": "response.output_text.delta", "item_id": "msg_" + t.respID,
                "output_index": 0, "content_index": 0, "delta": ch.Delta.Content,
            })
            t.text.WriteString(ch.Delta.Content)
        }
        for _, tc := range ch.Delta.ToolCalls {
            t.openToolItem(tc.Index, tc.ID, tc.Function.Name)
            if tc.Function.Arguments != "" {
                t.writeEvent("response.function_call_arguments.delta", map[string]interface{}{
                    "type": "response.function_call_arguments.delta",
                    "item_id": "fc_" + t.fcIDs[tc.Index], "output_index": t.outIdx,
                    "delta": tc.Function.Arguments,
                })
                t.fcArgs[tc.Index].WriteString(tc.Function.Arguments)
            }
        }
        if ch.FinishReason != nil {
            t.closeOpenItems()
        }
    }
    if chunk.Usage != nil {
        t.usage = &responsesUsage{
            InputTokens: chunk.Usage.PromptTokens, OutputTokens: chunk.Usage.CompletionTokens,
            TotalTokens: chunk.Usage.TotalTokens,
        }
    }
}

func (t *responsesStreamTranslator) emitCreated() {
    t.writeEvent("response.created", map[string]interface{}{
        "type": "response.created",
        "response": t.envelope("in_progress", nil, nil),
    })
    t.writeEvent("response.in_progress", map[string]interface{}{
        "type": "response.in_progress",
        "response": t.envelope("in_progress", nil, nil),
    })
}

func (t *responsesStreamTranslator) openTextItem() {
    if !t.textOpen {
        t.textOpen = true
        idx := t.outIdx
        t.outIdx++
        t.writeEvent("response.output_item.added", map[string]interface{}{
            "type": "response.output_item.added", "output_index": idx,
            "item": map[string]interface{}{
                "type": "message", "id": "msg_" + t.respID, "role": "assistant", "status": "in_progress",
                "content": []interface{}{},
            },
        })
        t.writeEvent("response.content_part.added", map[string]interface{}{
            "type": "response.content_part.added", "item_id": "msg_" + t.respID,
            "output_index": idx, "content_index": 0,
            "part": map[string]interface{}{"type": "output_text", "text": ""},
        })
    }
}

func (t *responsesStreamTranslator) openToolItem(index int, id, name string) {
    if t.fcOpen[index] {
        return
    }
    t.fcOpen[index] = true
    if id == "" {
        id = fmt.Sprintf("call_%s_%d", t.respID, index)
    }
    t.fcIDs[index] = id
    t.fcNames[index] = name
    t.fcArgs[index] = &strings.Builder{}
    idx := t.outIdx
    t.outIdx++
    t.writeEvent("response.output_item.added", map[string]interface{}{
        "type": "response.output_item.added", "output_index": idx,
        "item": map[string]interface{}{
            "type": "function_call", "id": "fc_" + id, "call_id": id,
            "name": name, "arguments": "", "status": "in_progress",
        },
    })
}

func (t *responsesStreamTranslator) closeOpenItems() {
    if t.textOpen {
        idx := 0 // text item is always the first emitted output
        t.writeEvent("response.output_text.done", map[string]interface{}{
            "type": "response.output_text.done", "item_id": "msg_" + t.respID,
            "output_index": idx, "content_index": 0, "text": t.text.String(),
        })
        t.writeEvent("response.content_part.done", map[string]interface{}{
            "type": "response.content_part.done", "item_id": "msg_" + t.respID,
            "output_index": idx, "content_index": 0,
            "part": map[string]interface{}{"type": "output_text", "text": t.text.String()},
        })
        t.writeEvent("response.output_item.done", map[string]interface{}{
            "type": "response.output_item.done", "output_index": idx,
            "item": map[string]interface{}{
                "type": "message", "id": "msg_" + t.respID, "role": "assistant",
                "status": "completed",
                "content": []responsesOutputContent{{Type: "output_text", Text: t.text.String()}},
            },
        })
        t.textOpen = false
        t.textEmitted = true
    }
    for i := range t.fcOpen {
        if !t.fcOpen[i] {
            continue
        }
        t.writeEvent("response.function_call_arguments.done", map[string]interface{}{
            "type": "response.function_call_arguments.done",
            "item_id": "fc_" + t.fcIDs[i], "output_index": t.outIdx,
            "arguments": t.fcArgs[i].String(),
        })
        t.writeEvent("response.output_item.done", map[string]interface{}{
            "type": "response.output_item.done", "output_index": t.outIdx,
            "item": map[string]interface{}{
                "type": "function_call", "id": "fc_" + t.fcIDs[i],
                "call_id": t.fcIDs[i], "name": t.fcNames[i],
                "arguments": t.fcArgs[i].String(), "status": "completed",
            },
        })
        t.fcOpen[i] = false
    }
}

func (t *responsesStreamTranslator) envelope(status string, output []responsesOutputItem, usage *responsesUsage) responsesEnvelope {
    id := t.respID
    if id == "" {
        id = fmt.Sprintf("resp_%d", t.createdAt)
    }
    if output == nil {
        output = []responsesOutputItem{}
    }
    return responsesEnvelope{
        ID: id, Object: "response", CreatedAt: t.createdAt,
        Status: status, Model: t.model, Output: output, Usage: usage,
    }
}

func (t *responsesStreamTranslator) emitCompleted() {
    if t.finished {
        return
    }
    t.finished = true
    t.closeOpenItems()
    output := t.assembledOutput()
    env := t.envelope("completed", output, t.usage)
    raw, _ := json.Marshal(env)
    t.writeEvent("response.completed", map[string]interface{}{
        "type": "response.completed", "response": json.RawMessage(raw),
    })
    fmt.Fprint(t.real, "data: [DONE]\n\n")
    t.Flush()
}

// finish closes out a stream that ended without [DONE] (handler error path
// already passed through raw bytes; nothing to translate).
func (t *responsesStreamTranslator) finish() {
    if t.started && !t.finished {
        t.emitCompleted()
    }
}

func (t *responsesStreamTranslator) assembledOutput() []responsesOutputItem {
    var out []responsesOutputItem
    if t.textEmitted || t.text.Len() > 0 {
        out = append(out, responsesOutputItem{
            Type: "message", ID: "msg_" + t.respID, Role: "assistant", Status: "completed",
            Content: []responsesOutputContent{{Type: "output_text", Text: t.text.String()}},
        })
    }
    // Preserve tool-call item order by index.
    idxs := make([]int, 0, len(t.fcIDs))
    for i := range t.fcIDs {
        idxs = append(idxs, i)
    }
    for i := 0; i < len(idxs); i++ {
        for j := i + 1; j < len(idxs); j++ {
            if idxs[j] < idxs[i] {
                idxs[i], idxs[j] = idxs[j], idxs[i]
            }
        }
    }
    for _, i := range idxs {
        args := ""
        if b := t.fcArgs[i]; b != nil {
            args = b.String()
        }
        out = append(out, responsesOutputItem{
            Type: "function_call", ID: "fc_" + t.fcIDs[i], Status: "completed",
            CallID: t.fcIDs[i], Name: t.fcNames[i], Arguments: args,
        })
    }
    if out == nil {
        out = []responsesOutputItem{}
    }
    return out
}

func (t *responsesStreamTranslator) writeEvent(event string, payload interface{}) {
    data, err := json.Marshal(payload)
    if err != nil {
        slog.Error("responses stream event marshal failed", "event", event, "error", err)
        return
    }
    fmt.Fprintf(t.real, "event: %s\ndata: %s\n\n", event, data)
    t.Flush()
}
