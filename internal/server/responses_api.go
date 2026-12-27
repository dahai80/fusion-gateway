package server

// #957: OpenAI Responses API on /v1/responses, backed by a deterministic
// translation to the Chat Completions pipeline. The full chat pipeline
// (attribution, task budget, DLP/PII, allowlist, routing, request logging)
// is inherited by re-invoking handleChatCompletions with a translated
// request; response translation happens in a wrapping ResponseWriter
// (responses_stream.go) so gateway enforcement stays identical for both
// wire formats.

import (
    "bytes"
    "github.com/fusion-gateway/fusion-gateway/internal/adapter"
    "encoding/json"
    "fmt"
    "io"
    "log/slog"
    "net/http"
    "strings"
)

// ResponsesFunctionTool is a Responses-format client tool definition.
type ResponsesFunctionTool struct {
    Type        string          `json:"type"`
    Name        string          `json:"name"`
    Description string          `json:"description,omitempty"`
    Parameters  json.RawMessage `json:"parameters,omitempty"`
    Strict      *bool           `json:"strict,omitempty"`
    // Namespace tools (Codex 0.180) carry nested function definitions; the
    // gateway flattens them to dotted chat function names.
    Tools []ResponsesFunctionTool `json:"tools,omitempty"`
}

// ResponsesInputMessage is one message-shaped input item.
type ResponsesInputMessage struct {
    Type    string          `json:"type,omitempty"`
    Role    string          `json:"role"`
    Content json.RawMessage `json:"content,omitempty"`
}

// ResponsesInputItem is a tagged union over the input array element shapes
// the gateway understands (message, function_call, function_call_output).
type ResponsesInputItem struct {
    Type              string `json:"type,omitempty"`
    Role              string `json:"role,omitempty"`
    Content           json.RawMessage `json:"content,omitempty"`
    CallID            string `json:"call_id,omitempty"`
    Name              string `json:"name,omitempty"`
    Arguments         string `json:"arguments,omitempty"`
    Output            string `json:"output,omitempty"`
}

// ResponsesRequest mirrors the subset of the OpenAI Responses API the
// gateway accepts. Unknown fields decode-and-drop; previous_response_id is
// rejected explicitly (the gateway is stateless — store:false semantics).
type ResponsesRequest struct {
    Model                string                  `json:"model"`
    Input                json.RawMessage         `json:"input,omitempty"`
    Instructions         string                  `json:"instructions,omitempty"`
    Stream               bool                    `json:"stream"`
    Store                *bool                   `json:"store,omitempty"`
    PreviousResponseID   string                  `json:"previous_response_id,omitempty"`
    MaxOutputTokens      *int                    `json:"max_output_tokens,omitempty"`
    Temperature          *float64                `json:"temperature,omitempty"`
    TopP                 *float64                `json:"top_p,omitempty"`
    Tools                []ResponsesFunctionTool `json:"tools,omitempty"`
    ToolChoice           json.RawMessage         `json:"tool_choice,omitempty"`
    Reasoning            json.RawMessage         `json:"reasoning,omitempty"`
    Text                 json.RawMessage         `json:"text,omitempty"`
    ParallelToolCalls    *bool                   `json:"parallel_tool_calls,omitempty"`
    Metadata             json.RawMessage         `json:"metadata,omitempty"`
}

// responsesBodySize caps /v1/responses request bodies (same default as chat).
const responsesBodySize = 5 << 20

func (s *Server) handleResponses(w http.ResponseWriter, r *http.Request) {
    if r.Method != http.MethodPost {
        http.Error(w, `{"error":{"message":"Method not allowed","type":"invalid_request"}}`, http.StatusMethodNotAllowed)
        return
    }
    maxBody := int64(s.cfg.Config.Server.MaxRequestBodySize)
    if maxBody <= 0 {
        maxBody = responsesBodySize
    }
    body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
    if err != nil {
        http.Error(w, `{"error":{"message":"Failed to read request","type":"invalid_request"}}`, http.StatusBadRequest)
        return
    }
    defer r.Body.Close()

    var rr ResponsesRequest
    if err := json.Unmarshal(body, &rr); err != nil {
        slog.Error("invalid json in responses request", "error", err)
        http.Error(w, `{"error":{"message":"Invalid JSON","type":"invalid_request"}}`, http.StatusBadRequest)
        return
    }
    if rr.PreviousResponseID != "" {
        slog.Info("responses request rejected: previous_response_id unsupported (gateway is stateless)", "id", rr.PreviousResponseID)
        http.Error(w, `{"error":{"message":"previous_response_id is not supported (the gateway runs stateless; send the full conversation in input)","type":"invalid_request_error"}}`, http.StatusBadRequest)
        return
    }

    chatReq, convErr := responsesToChatRequest(&rr)
    if convErr != "" {
        slog.Warn("responses request conversion failed", "error", convErr)
        http.Error(w, fmt.Sprintf(`{"error":{"message":"%s","type":"invalid_request_error"}}`, convErr), http.StatusBadRequest)
        return
    }
    chatBody, err := json.Marshal(chatReq)
    if err != nil {
        slog.Error("responses to chat re-encode failed", "error", err)
        http.Error(w, `{"error":{"message":"Internal conversion failure","type":"server_error"}}`, http.StatusInternalServerError)
        return
    }

    slog.Info("responses request translated to chat pipeline (#957)",
        "model", rr.Model, "stream", rr.Stream, "input_items", chatReqMessagesLen(chatBody))

    // Re-dispatch into the chat pipeline with a translated body. The original
    // request carries the auth/attribution headers; only the body swaps.
    chatHTTP := r.Clone(r.Context())
    chatHTTP.Body = io.NopCloser(bytes.NewReader(chatBody))
    chatHTTP.ContentLength = int64(len(chatBody))
    chatHTTP.Header.Set("Content-Type", "application/json")

    if rr.Stream {
        tw := newResponsesStreamTranslator(w)
        s.handleChatCompletions(tw, chatHTTP)
        tw.finish()
        return
    }
    cw := newResponsesCaptureWriter(w)
    s.handleChatCompletions(cw, chatHTTP)
    cw.flushTranslated()
}

func chatReqMessagesLen(body []byte) int {
    var probe struct {
        Messages []json.RawMessage `json:"messages"`
    }
    if json.Unmarshal(body, &probe) != nil {
        return 0
    }
    return len(probe.Messages)
}

// responsesContentText extracts the text of a Responses content payload:
// a plain string or an array of typed parts (input_text/output_text).
func responsesContentText(raw json.RawMessage) (string, bool) {
    if len(raw) == 0 {
        return "", true
    }
    var s string
    if json.Unmarshal(raw, &s) == nil {
        return s, true
    }
    var parts []struct {
        Type string `json:"type"`
        Text string `json:"text"`
    }
    if json.Unmarshal(raw, &parts) == nil {
        var b strings.Builder
        for _, p := range parts {
            if b.Len() > 0 {
                b.WriteString("\n")
            }
            b.WriteString(p.Text)
        }
        return b.String(), true
    }
    return "", false
}

// responsesToChatRequest maps a Responses request onto the Chat Completions
// shape. The returned error string is a client-visible conversion failure.
func responsesToChatRequest(rr *ResponsesRequest) (*adapter.ChatRequest, string) {
    chat := &adapter.ChatRequest{
        Model:       rr.Model,
        Stream:      rr.Stream,
        Temperature: rr.Temperature,
        TopP:        rr.TopP,
    }
    if rr.MaxOutputTokens != nil {
        mt := *rr.MaxOutputTokens
        chat.MaxTokens = &mt
    }

    // Responses responses always report usage; ask the chat pipeline for the
    // terminal usage frame unconditionally (the translator consumes it for
    // response.completed).
    chat.StreamOptions = &adapter.StreamOptions{IncludeUsage: true}

    if rr.Instructions != "" {
        chat.Messages = append(chat.Messages, adapter.ChatMessage{
            Role: "system", Content: rr.Instructions,
        })
    }

    if len(rr.Input) > 0 {
        var inputStr string
        if json.Unmarshal(rr.Input, &inputStr) == nil {
            chat.Messages = append(chat.Messages, adapter.ChatMessage{
                Role: "user", Content: inputStr,
            })
        } else {
            var items []ResponsesInputItem
            if err := json.Unmarshal(rr.Input, &items); err != nil {
                return nil, "input must be a string or an array of input items"
            }
            for _, item := range items {
                switch item.Type {
                case "", "message":
                    text, ok := responsesContentText(item.Content)
                    if !ok {
                        return nil, "unsupported message content shape (expected string or text-part array)"
                    }
                    role := item.Role
                    if role == "" {
                        role = "user"
                    }
                    if role == "developer" {
                        role = "system"
                    }
                    chat.Messages = append(chat.Messages, adapter.ChatMessage{
                        Role: role, Content: text,
                    })
                case "function_call":
                    chat.Messages = append(chat.Messages, adapter.ChatMessage{
                        Role: "assistant",
                        Content: nil,
                        ToolCalls: []responsesToolCall{{
                            ID: item.CallID, Type: "function",
                            Function: responsesFunctionCall{Name: item.Name, Arguments: item.Arguments},
                        }},
                    })
                case "function_call_output":
                    chat.Messages = append(chat.Messages, adapter.ChatMessage{
                        Role: "tool", Content: item.Output, ToolCallID: item.CallID,
                    })
                case "reasoning":
                    // Reasoning items carry model-internal state the gateway
                    // does not replay (store:false contract). Drop silently.
                    slog.Debug("responses input item dropped: reasoning")
                default:
                    slog.Warn("responses input item type ignored", "type", item.Type)
                }
            }
        }
    }

    var tools []responsesChatTool
    addTool := func(name, description string, params json.RawMessage) {
        tools = append(tools, responsesChatTool{
            Type: "function",
            Function: responsesFunctionDef{
                Name: name, Description: description, Parameters: params,
            },
        })
    }
    for _, t := range rr.Tools {
        switch t.Type {
        case "", "function":
            addTool(t.Name, t.Description, t.Parameters)
        case "namespace":
            // Codex namespaced tool group: flatten to "ns.tool" chat names
            // (dotted, so the response-side rewrite restores the exact name
            // the client dispatched on). Server-side groups the gateway
            // cannot host are skipped per nested entry.
            for _, nested := range t.Tools {
                if nested.Type != "" && nested.Type != "function" {
                    slog.Warn("responses namespace nested tool dropped", "namespace", t.Name, "type", nested.Type)
                    continue
                }
                addTool(t.Name+"."+nested.Name, nested.Description, nested.Parameters)
            }
        case "web_search":
            // Server-side web search is not hosted by the gateway; Codex
            // treats a missing web_search tool as "no web access".
            slog.Info("responses server-side web_search tool dropped", "model", rr.Model)
        default:
            slog.Warn("responses tool type ignored", "type", t.Type, "name", t.Name)
        }
    }
    if len(tools) > 0 {
        chat.Tools = tools
    }
    if len(rr.ToolChoice) > 0 {
        var choice string
        if json.Unmarshal(rr.ToolChoice, &choice) == nil {
            chat.ToolChoice = choice
        } else {
            var obj struct {
                Type string `json:"type"`
                Name string `json:"name"`
            }
            if json.Unmarshal(rr.ToolChoice, &obj) == nil && obj.Type == "function" {
                chat.ToolChoice = map[string]interface{}{
                    "type": "function",
                    "function": map[string]string{"name": obj.Name},
                }
            }
        }
    }

    // text.format maps onto chat response_format when a schema is present.
    if len(rr.Text) > 0 {
        var textOpt struct {
            Format *struct {
                Type       string          `json:"type"`
                Name       string          `json:"name"`
                Schema     json.RawMessage `json:"schema"`
                JSONSchema json.RawMessage `json:"json_schema"`
            } `json:"format"`
        }
        if json.Unmarshal(rr.Text, &textOpt) == nil && textOpt.Format != nil {
            f := textOpt.Format
            switch f.Type {
            case "json_object":
                chat.ResponseFormat = map[string]string{"type": "json_object"}
            case "json_schema":
                schema := f.Schema
                if len(schema) == 0 {
                    schema = f.JSONSchema
                }
                if len(schema) > 0 {
                    chat.ResponseFormat = map[string]interface{}{
                        "type": "json_schema",
                        "json_schema": map[string]interface{}{
                            "name": f.Name, "schema": json.RawMessage(schema),
                        },
                    }
                }
            }
        }
    }
    return chat, ""
}

// responsesToolCall mirrors an OpenAI tool_calls entry (assistant side).
type responsesToolCall struct {
    ID       string                 `json:"id"`
    Type     string                 `json:"type"`
    Function responsesFunctionCall  `json:"function"`
}

// responsesFunctionCall is the {name, arguments} pair of a tool call.
type responsesFunctionCall struct {
    Name      string `json:"name"`
    Arguments string `json:"arguments"`
}

// responsesChatTool is a Chat Completions tool definition.
type responsesChatTool struct {
    Type     string              `json:"type"`
    Function responsesFunctionDef `json:"function"`
}

// responsesFunctionDef is the function descriptor inside a chat tool.
type responsesFunctionDef struct {
    Name        string          `json:"name"`
    Description string          `json:"description,omitempty"`
    Parameters  json.RawMessage `json:"parameters,omitempty"`
}
