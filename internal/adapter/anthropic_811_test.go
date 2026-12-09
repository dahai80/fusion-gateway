package adapter

// #811: OpenAI-to-Anthropic bridge must not silently drop non-function
// tool entries — Anthropic server-side tools pass through verbatim,
// unrecognized shapes warn and drop.

import (
    "encoding/json"
    "strings"
    "testing"
)

func tools811(t *testing.T, tools any) *AnthropicRequest {
    t.Helper()
    req := &ChatRequest{
        Model: "claude-test",
        Tools: tools,
    }
    return OpenAIToAnthropic(req)
}

// Test811_ServerToolPassthrough: an Anthropic server tool entry rides the
// bridge with type/name preserved and extra fields verbatim.
func Test811_ServerToolPassthrough(t *testing.T) {
    antReq := tools811(t, []interface{}{
        map[string]interface{}{
            "type":     "web_search_20250305",
            "name":     "web_search",
            "max_uses": float64(3),
        },
    })
    if len(antReq.Tools) != 1 {
        t.Fatalf("expected 1 tool, got %d", len(antReq.Tools))
    }
    tool := antReq.Tools[0]
    if tool.Type != "web_search_20250305" || tool.Name != "web_search" {
        t.Fatalf("type/name lost: %+v", tool)
    }
    if tool.InputSchema != nil {
        t.Fatalf("server tool must not carry input_schema: %s", tool.InputSchema)
    }
    out, err := json.Marshal(tool)
    if err != nil {
        t.Fatalf("marshal: %v", err)
    }
    var wire map[string]interface{}
    if err := json.Unmarshal(out, &wire); err != nil {
        t.Fatalf("wire unmarshal: %v", err)
    }
    if wire["max_uses"] != float64(3) {
        t.Fatalf("max_uses lost on wire: %v", wire)
    }
    if _, has := wire["input_schema"]; has {
        t.Fatalf("input_schema must be absent for server tools: %s", out)
    }
    if _, has := wire["extra"]; has {
        t.Fatalf("internal Extra field leaked to wire: %s", out)
    }
}

// Test811_FunctionToolStillConverts: the function shape keeps its
// conversion (name/description/input_schema, no type on the wire).
func Test811_FunctionToolStillConverts(t *testing.T) {
    antReq := tools811(t, []interface{}{
        map[string]interface{}{
            "type": "function",
            "function": map[string]interface{}{
                "name":        "get_weather",
                "description": "weather lookup",
                "parameters":  map[string]interface{}{"type": "object"},
            },
        },
    })
    if len(antReq.Tools) != 1 {
        t.Fatalf("expected 1 tool, got %d", len(antReq.Tools))
    }
    tool := antReq.Tools[0]
    if tool.Name != "get_weather" || tool.Type != "" || tool.InputSchema == nil {
        t.Fatalf("function tool conversion regressed: %+v", tool)
    }
    out, _ := json.Marshal(tool)
    if strings.Contains(string(out), "max_uses") {
        t.Fatalf("function tool must not carry passthrough fields: %s", out)
    }
}

// Test811_UnrecognizedToolDroppedWithWarn: an entry matching neither shape
// is dropped (not forwarded) — the warn path keeps it observable.
func Test811_UnrecognizedToolDroppedWithWarn(t *testing.T) {
    antReq := tools811(t, []interface{}{
        map[string]interface{}{"type": "mystery_type"},
        "not-even-a-map",
    })
    if len(antReq.Tools) != 0 {
        t.Fatalf("unrecognized entries must be dropped, got %d", len(antReq.Tools))
    }
}

// Test811_MixedToolsOrder: function and server tools coexist in one
// request and both reach the wire.
func Test811_MixedToolsOrder(t *testing.T) {
    antReq := tools811(t, []interface{}{
        map[string]interface{}{
            "type": "function",
            "function": map[string]interface{}{
                "name":       "get_weather",
                "parameters": map[string]interface{}{"type": "object"},
            },
        },
        map[string]interface{}{
            "type": "web_search_20250305",
            "name": "web_search",
        },
    })
    if len(antReq.Tools) != 2 {
        t.Fatalf("expected 2 tools, got %d", len(antReq.Tools))
    }
    if antReq.Tools[0].Name != "get_weather" || antReq.Tools[1].Type != "web_search_20250305" {
        t.Fatalf("mixed conversion order broken: %+v", antReq.Tools)
    }
}

// Test811_ReverseSkipsServerTools: Anthropic-plane to OpenAI-plane
// conversion skips server tools instead of emitting broken function
// entries.
func Test811_ReverseSkipsServerTools(t *testing.T) {
    antReq := &AnthropicRequest{
        Model: "claude-test",
        Tools: []AnthropicTool{
            {Name: "get_weather", InputSchema: json.RawMessage(`{"type":"object"}`)},
            {Type: "web_search_20250305", Name: "web_search"},
        },
    }
    chatReq := AnthropicToOpenAIChatRequest(antReq)
    raw, err := json.Marshal(chatReq.Tools)
    if err != nil {
        t.Fatalf("marshal: %v", err)
    }
    if strings.Contains(string(raw), "web_search") {
        t.Fatalf("server tool leaked into openai plane: %s", raw)
    }
    var got []interface{}
    if err := json.Unmarshal(raw, &got); err != nil {
        t.Fatalf("unmarshal: %v", err)
    }
    if len(got) != 1 {
        t.Fatalf("expected 1 function tool, got %d: %s", len(got), raw)
    }
}
