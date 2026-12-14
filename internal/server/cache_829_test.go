package server

// #829: response-cache poisoning guard — per-model cache allowlist plus the
// non-stop finish_reason rejection in cacheWorthyChatResponse.

import (
    "testing"

    "github.com/fusion-gateway/fusion-gateway/internal/adapter"
    "github.com/fusion-gateway/fusion-gateway/internal/config"
)

func Test829_FinishReasonNonStopNotCacheable(t *testing.T) {
    truncated := &adapter.ChatResponse{Choices: []adapter.ChatChoice{{
        Message: map[string]interface{}{"content": "partial garbage", "role": "assistant"}, FinishReason: "length",
    }}}
    if cacheWorthyChatResponse(truncated) {
        t.Fatalf("finish_reason=length must not be cached")
    }
    anomaly := &adapter.ChatResponse{Choices: []adapter.ChatChoice{{
        Message: map[string]interface{}{"content": "vendor error text", "role": "assistant"}, FinishReason: "content_filter",
    }}}
    if cacheWorthyChatResponse(anomaly) {
        t.Fatalf("finish_reason=content_filter must not be cached")
    }
    complete := &adapter.ChatResponse{Choices: []adapter.ChatChoice{{
        Message: map[string]interface{}{"content": "good envelope", "role": "assistant"}, FinishReason: "stop",
    }}}
    if !cacheWorthyChatResponse(complete) {
        t.Fatalf("finish_reason=stop must stay cacheable")
    }
    // Legacy providers that never set finish_reason keep the old behavior.
    legacy := &adapter.ChatResponse{Choices: []adapter.ChatChoice{{
        Message: map[string]interface{}{"content": "legacy content", "role": "assistant"},
    }}}
    if !cacheWorthyChatResponse(legacy) {
        t.Fatalf("empty finish_reason must stay cacheable (legacy)")
    }
    // Tool-call-only responses with finish_reason "tool_calls" (the OpenAI
    // convention for a complete tool-call turn) stay cacheable.
    toolComplete := &adapter.ChatResponse{Choices: []adapter.ChatChoice{{
        Message: map[string]interface{}{"tool_calls": []interface{}{}, "content": ""}, FinishReason: "tool_calls",
    }}}
    if !cacheWorthyChatResponse(toolComplete) {
        t.Fatalf("tool_calls finish reason must stay cacheable")
    }
    // But a truncated tool-call turn is still rejected.
    toolTruncated := &adapter.ChatResponse{Choices: []adapter.ChatChoice{{
        Message: map[string]interface{}{"tool_calls": []interface{}{}, "content": ""}, FinishReason: "length",
    }}}
    if cacheWorthyChatResponse(toolTruncated) {
        t.Fatalf("non-stop tool-call response must not be cached")
    }
}

func Test829_CacheModelAllowlist(t *testing.T) {
    s := newTestServerIdentity()
    s.cfg.Config.Cache.ChatModels = []string{"local-*"}

    if !s.cacheModelCacheable("local-qwen3.5") {
        t.Fatalf("prefix match must be cacheable")
    }
    if s.cacheModelCacheable("glm-5") {
        t.Fatalf("non-matching model must be excluded from the cache")
    }

    // Empty allowlist = everything cacheable (legacy default).
    s2 := newTestServerIdentity()
    if !s2.cacheModelCacheable("glm-5") {
        t.Fatalf("empty allowlist must cache every model")
    }
    // "*" allowlist.
    s3 := newTestServerIdentity()
    s3.cfg.Config.Cache.ChatModels = []string{"*"}
    if !s3.cacheModelCacheable("anything") {
        t.Fatalf("wildcard must cache every model")
    }
}

func Test829_AllowlistDefaultsByteIdentical(t *testing.T) {
    cfg := config.DefaultConfig()
    if len(cfg.Cache.ChatModels) != 0 {
        t.Fatalf("default chat_models must be empty, got %v", cfg.Cache.ChatModels)
    }
}
