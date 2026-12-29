package server

// V2.2.1 execution-gateway acceptance: task-policy enforcement through the
// real /v1/chat/completions handler with a fake provider — forged/invalid/
// no_llm/route-mismatch fail closed, no_cache physically bypasses both
// caches (no-cache counter assertions via the provider call count).

import (
    "net/http"
    "net/http/httptest"
    "strings"
    "testing"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/adapter"
    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/middleware"
    "github.com/fusion-gateway/fusion-gateway/internal/taskpolicy"
)

const tpE2EBody = `{"model":"qwen2.5-7b","messages":[{"role":"user","content":"commercial run prompt"}]}`

const tpLocalOnly = `{"tenant_id":"t-1","run_id":"run-e2e","policy_version":"v2.2.1","model_scope":"local_only","allowed_backends":["local"],"max_daily_tokens":1000000,"no_cache":true}`

// The test harness router resolves the "fusion-mlx" provider through the
// cloud decision path (CloudDefault = "fusion-mlx"), so cache/quota paths
// bind with explicit scope allowing the cloud backend.
const tpExplicit = `{"tenant_id":"t-1","run_id":"run-e2e","policy_version":"v2.2.1","model_scope":"explicit","allowed_backends":["cloud"],"max_daily_tokens":1000000,"no_cache":true}`

func tpChatRequest(t *testing.T, body, policy string, master bool, cfg *config.ConfigSnapshot) *http.Request {
    t.Helper()
    req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
    if policy != "" {
        req.Header.Set(taskpolicy.HeaderTaskPolicy, policy)
    }
    ctx := middleware.ContextWithPrincipal(req.Context(), &middleware.Principal{IsMaster: master})
    return req.WithContext(config.WithSnapshot(ctx, cfg))
}

func tpE2EServer(t *testing.T, localHealthy bool) (*countingProvider, *Server) {
    t.Helper()
    s := newTestServerR2()
    provider := &countingProvider{
        mockProvider: mockProvider{
            name:    "fusion-mlx",
            healthy: localHealthy,
            chatResp: &adapter.ChatResponse{
                ID: "cmpl-tp", Object: "chat.completion", Created: time.Now().Unix(), Model: "qwen2.5-7b",
                Choices: []adapter.ChatChoice{{Index: 0, Message: map[string]interface{}{"role": "assistant", "content": "fresh answer"}, FinishReason: "stop"}},
                Usage:   adapter.UsageResponse{PromptTokens: 8, CompletionTokens: 12, TotalTokens: 20},
            },
        },
    }
    s.pool.Register("fusion-mlx", provider, config.BackendConfig{Type: "fusion-mlx", Enabled: true, BaseURL: "http://localhost:0"})
    s.cfg.Config.Routing.Fallback.CloudDefault = "fusion-mlx"
    return provider, s
}

func TestTaskPolicyE2E_NoCacheNeverServesNeverStores(t *testing.T) {
    provider, s := tpE2EServer(t, true)
    defer s.cache.Close()

    rec1 := tpE2ERun(t, s, tpE2EBody, tpExplicit)
    if rec1.Code != http.StatusOK {
        t.Fatalf("bound request must succeed, got %d body=%s", rec1.Code, rec1.Body.String())
    }
    rec2 := tpE2ERun(t, s, tpE2EBody, tpExplicit)
    if rec2.Code != http.StatusOK {
        t.Fatalf("second bound request must succeed, got %d", rec2.Code)
    }
    if got := rec2.Header().Get("X-Cache"); got == "HIT" {
        t.Fatal("no_cache binding must never serve from the exact cache")
    }
    if n := provider.calls.Load(); n != 2 {
        t.Fatalf("no_cache binding must hit the provider once per request, got %d calls", n)
    }

    // Control: the same payload without a binding caches normally.
    rec3 := tpE2ERun(t, s, tpE2EBody, "")
    if rec3.Code != http.StatusOK {
        t.Fatalf("control request must succeed, got %d", rec3.Code)
    }
    rec4 := tpE2ERun(t, s, tpE2EBody, "")
    if got := rec4.Header().Get("X-Cache"); got != "HIT" {
        t.Fatalf("control repeat must serve from cache, got X-Cache %q", got)
    }
}

func tpE2ERun(t *testing.T, s *Server, body, policy string) *httptest.ResponseRecorder {
    t.Helper()
    rec := httptest.NewRecorder()
    req := tpChatRequest(t, body, policy, true, s.cfg)
    s.handleChatCompletions(rec, req)
    return rec
}

func TestTaskPolicyE2E_ForgedFailsClosed(t *testing.T) {
    provider, s := tpE2EServer(t, true)
    defer s.cache.Close()

    rec := httptest.NewRecorder()
    req := tpChatRequest(t, tpE2EBody, tpLocalOnly, false, s.cfg) // untrusted caller
    s.handleChatCompletions(rec, req)
    if rec.Code != http.StatusForbidden {
        t.Fatalf("forged binding must 403, got %d body=%s", rec.Code, rec.Body.String())
    }
    if n := provider.calls.Load(); n != 0 {
        t.Fatalf("forged binding must stop before provider traffic, got %d calls", n)
    }
}

func TestTaskPolicyE2E_GarbageFailsClosed(t *testing.T) {
    _, s := tpE2EServer(t, true)
    defer s.cache.Close()

    rec := tpE2ERun(t, s, tpE2EBody, "{not json")
    if rec.Code != http.StatusForbidden {
        t.Fatalf("garbage binding must 403, got %d body=%s", rec.Code, rec.Body.String())
    }
}

func TestTaskPolicyE2E_NoLLMStopsBeforeProvider(t *testing.T) {
    provider, s := tpE2EServer(t, true)
    defer s.cache.Close()

    noLLM := `{"tenant_id":"t-1","run_id":"run-e2e","policy_version":"v2.2.1","model_scope":"no_llm","max_daily_tokens":1000,"no_cache":true}`
    rec := tpE2ERun(t, s, tpE2EBody, noLLM)
    if rec.Code != http.StatusForbidden {
        t.Fatalf("no_llm must 403 before selection, got %d body=%s", rec.Code, rec.Body.String())
    }
    if !strings.Contains(rec.Body.String(), "no_llm") {
        t.Fatalf("no_llm rejection must name the scope, got %s", rec.Body.String())
    }
    if n := provider.calls.Load(); n != 0 {
        t.Fatalf("no_llm must return before provider selection, got %d calls", n)
    }
}

func TestTaskPolicyE2E_LocalOnlyRejectsCloudFallback(t *testing.T) {
    provider, s := tpE2EServer(t, false) // local unhealthy: router falls to cloud
    defer s.cache.Close()

    rec := tpE2ERun(t, s, tpE2EBody, tpLocalOnly)
    if rec.Code != http.StatusForbidden {
        t.Fatalf("cloud fallback under local_only must 403, got %d body=%s", rec.Code, rec.Body.String())
    }
    if !strings.Contains(rec.Body.String(), "local_only") {
        t.Fatalf("rejection must name local_only, got %s", rec.Body.String())
    }
    if n := provider.calls.Load(); n != 0 {
        t.Fatalf("route mismatch must stop before provider traffic, got %d calls", n)
    }
}

func TestTaskPolicyE2E_QuotaExhaustedFailsClosed(t *testing.T) {
    provider, s := tpE2EServer(t, true)
    defer s.cache.Close()

    tiny := `{"tenant_id":"t-1","run_id":"run-quota","policy_version":"v2.2.1","model_scope":"explicit","allowed_backends":["cloud"],"max_daily_tokens":1,"no_cache":true}`
    rec := tpE2ERun(t, s, tpE2EBody, tiny)
    if rec.Code != http.StatusForbidden {
        t.Fatalf("exhausted quota must 403, got %d body=%s", rec.Code, rec.Body.String())
    }
    if !strings.Contains(rec.Body.String(), "max_daily_tokens") {
        t.Fatalf("rejection must name max_daily_tokens, got %s", rec.Body.String())
    }
    if n := provider.calls.Load(); n != 0 {
        t.Fatalf("quota exhaustion must stop before provider traffic, got %d calls", n)
    }
}
