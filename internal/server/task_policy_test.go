package server

import (
    "context"
    "net/http/httptest"
    "strings"
    "testing"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/middleware"
    "github.com/fusion-gateway/fusion-gateway/internal/router"
    "github.com/fusion-gateway/fusion-gateway/internal/taskpolicy"
)

const validPolicyJSON = `{"tenant_id":"t-1","run_id":"run-1","policy_version":"v2.2.1","model_scope":"local_only","allowed_backends":["local"],"max_daily_tokens":100000,"no_cache":true}`

func principalCtx(master bool, keyName string) context.Context {
    p := &middleware.Principal{IsMaster: master}
    if !master {
        p.KeyConfig = &config.AuthKeyConfig{Name: keyName}
    }
    return middleware.ContextWithPrincipal(context.Background(), p)
}

func TestTaskPolicyAdmitNoHeader(t *testing.T) {
    w := httptest.NewRecorder()
    r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
    b := taskPolicyAdmit(w, r, principalCtx(true, "master"), router.RouteDecision{Backend: router.LocalBackend})
    if b != nil {
        t.Fatal("no header = ordinary chat, no binding")
    }
    if w.Body.Len() != 0 {
        t.Fatalf("no header must not write a response, got %s", w.Body.String())
    }
}

func TestTaskPolicyAdmitForgedRejected(t *testing.T) {
    w := httptest.NewRecorder()
    r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
    r.Header.Set(taskpolicy.HeaderTaskPolicy, validPolicyJSON)
    r = r.WithContext(principalCtx(false, "random-key"))
    if b := taskPolicyAdmit(w, r, r.Context(), router.RouteDecision{Backend: router.LocalBackend}); b != nil {
        t.Fatal("forged binding must not resolve")
    }
    if w.Code != 403 {
        t.Fatalf("forged binding must fail closed with 403, got %d", w.Code)
    }
    if !strings.Contains(w.Body.String(), "task policy") {
        t.Fatalf("rejection must name the task policy, got %s", w.Body.String())
    }
}

func TestTaskPolicyAdmitGarbageRejected(t *testing.T) {
    w := httptest.NewRecorder()
    r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
    r.Header.Set(taskpolicy.HeaderTaskPolicy, "not json")
    r = r.WithContext(principalCtx(true, "master"))
    if b := taskPolicyAdmit(w, r, r.Context(), router.RouteDecision{Backend: router.LocalBackend}); b != nil {
        t.Fatal("garbage binding must not resolve")
    }
    if w.Code != 403 {
        t.Fatalf("garbage binding must fail closed with 403, got %d", w.Code)
    }
}

func TestTaskPolicyAdmitValidTrusted(t *testing.T) {
    w := httptest.NewRecorder()
    r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
    r.Header.Set(taskpolicy.HeaderTaskPolicy, validPolicyJSON)
    r = r.WithContext(principalCtx(true, "master"))
    b := taskPolicyAdmit(w, r, r.Context(), router.RouteDecision{Backend: router.LocalBackend})
    if b == nil || b.RunID != "run-1" {
        t.Fatalf("trusted valid binding must resolve, got %+v", b)
    }
    if w.Body.Len() != 0 {
        t.Fatalf("valid binding must not write a response, got %s", w.Body.String())
    }
}

func TestTaskPolicyTrustedKeyAllowed(t *testing.T) {
    w := httptest.NewRecorder()
    r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
    r.Header.Set(taskpolicy.HeaderTaskPolicy, validPolicyJSON)
    ctx := middleware.ContextWithPrincipal(context.Background(), &middleware.Principal{
        KeyConfig: &config.AuthKeyConfig{Name: "factory-ai"},
    })
    // trustedKeys includes the caller's key name.
    b := taskPolicyAdmitWithKeys(w, r, ctx, router.RouteDecision{Backend: router.LocalBackend}, []string{"factory-ai"})
    if b == nil {
        t.Fatal("whitelisted trusted key must resolve")
    }
}

func TestTaskPolicyNoLLMRejectedBeforeRoute(t *testing.T) {
    w := httptest.NewRecorder()
    r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
    r.Header.Set(taskpolicy.HeaderTaskPolicy,
        `{"tenant_id":"t-1","run_id":"run-1","policy_version":"v2.2.1","model_scope":"no_llm","max_daily_tokens":1,"no_cache":true}`)
    r = r.WithContext(principalCtx(true, "master"))
    if b := taskPolicyAdmit(w, r, r.Context(), router.RouteDecision{Backend: router.LocalBackend}); b != nil {
        t.Fatal("no_llm must never admit")
    }
    if w.Code != 403 || !strings.Contains(w.Body.String(), "no_llm") {
        t.Fatalf("no_llm must reject naming the scope, got %d %s", w.Code, w.Body.String())
    }
}

func TestTaskPolicyRouteMismatchRejected(t *testing.T) {
    w := httptest.NewRecorder()
    r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
    r.Header.Set(taskpolicy.HeaderTaskPolicy, validPolicyJSON)
    r = r.WithContext(principalCtx(true, "master"))
    if b := taskPolicyAdmit(w, r, r.Context(), router.RouteDecision{Backend: router.CloudBackend, CloudTarget: "http://127.0.0.1:9"}); b != nil {
        t.Fatal("route mismatch must not resolve")
    }
    if w.Code != 403 || !strings.Contains(w.Body.String(), "local_only") {
        t.Fatalf("cloud decision under local_only must reject, got %d %s", w.Code, w.Body.String())
    }
}

func TestTaskPolicyNoCacheForcesCacheBypass(t *testing.T) {
    b := taskpolicy.Binding{NoCache: true}
    ctx := withTaskPolicyNoCache(context.Background(), b)
    if !exactCacheBypassed(ctx) {
        t.Fatal("task policy no_cache must force the exact-cache bypass")
    }
    if !taskPolicyNoCacheActive(ctx) {
        t.Fatal("flag must be observable for audit")
    }
    if exactCacheBypassed(context.Background()) {
        t.Fatal("plain requests stay cacheable")
    }
}

func TestTaskPolicyNoCacheBlocksWarmPrefix(t *testing.T) {
    ctx := withTaskPolicyNoCache(context.Background(), taskpolicy.Binding{NoCache: true})
    if warmPrefixAllowed(ctx) {
        t.Fatal("no_cache must disable warm-prefix reuse/write-back")
    }
    if !warmPrefixAllowed(context.Background()) {
        t.Fatal("plain requests keep warm-prefix behavior")
    }
}

func TestTaskPolicyQuotaExhaustedFailsClosed(t *testing.T) {
    s := &Server{}
    tiny := taskpolicy.Binding{
        TenantID: "t-1", RunID: "run-q", PolicyVersion: "v2.2.1",
        ModelScope: taskpolicy.ScopeLocalOnly, MaxDailyTokens: 10, NoCache: true,
    }
    w := httptest.NewRecorder()
    // First request: estimate fits.
    if !s.taskPolicyChargeQuota(w, tiny, 10) {
        t.Fatalf("first charge within quota must pass, got %d %s", w.Code, w.Body.String())
    }
    // Second request: any further estimate exhausts — retries, fallbacks,
    // subtasks, summaries all count against the same binding.
    w = httptest.NewRecorder()
    if s.taskPolicyChargeQuota(w, tiny, 1) {
        t.Fatal("exhausted quota must fail closed")
    }
    if w.Code != 403 || !strings.Contains(w.Body.String(), "max_daily_tokens") {
        t.Fatalf("exhausted quota must reject naming max_daily_tokens, got %d %s", w.Code, w.Body.String())
    }
}
