package server

import (
    "context"
    "encoding/json"
    "errors"
    "log/slog"
    "net/http"
    "net/http/httptest"
    "strings"
    "testing"

    "github.com/fusion-gateway/fusion-gateway/internal/adapter"
    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/middleware"
    "github.com/fusion-gateway/fusion-gateway/internal/modelpolicy"
    "github.com/fusion-gateway/fusion-gateway/internal/router"
    "github.com/fusion-gateway/fusion-gateway/internal/shell"
    "github.com/fusion-gateway/fusion-gateway/internal/store"
)

func TestResolveRoleUsesAuthenticatedTenantOverrideAndIgnoresSpoofedHeader(t *testing.T) {
    s := newTestServer()
    s.cfg.Config.Backends = map[string]config.BackendConfig{"cloud": {Enabled: true}}
    s.pool.Register("cloud", &mockProvider{name: "cloud", healthy: true}, config.BackendConfig{Enabled: true})
    s.cfg.Config.Roles = map[string]config.RoleConfig{
        "role:research": {
            Primary: "cloud/primary",
            Overrides: map[string]string{"tenant-a": "cloud/tenant"},
        },
    }
    ctx := adapter.WithTenant(context.Background(), "tenant-a")
    got, err := s.resolveRole(ctx, "role:research")
    if err != nil {
        t.Fatalf("authenticated override rejected: %v", err)
    }
    if got.Bare != "tenant" || got.Backend != "cloud" {
        t.Fatalf("got %q, want cloud/tenant", got.Qualified())
    }

    anonymous, err := s.resolveRole(context.Background(), "role:research")
    if err != nil || anonymous.Bare != "primary" {
        t.Fatalf("client-only request selected tenant override: %+v, %v", anonymous, err)
    }
}

func TestResolveRoleSkipsUnhealthyAndSlowPrimary(t *testing.T) {
    roleLatencyMu.Lock()
    previousLatencies := roleLatencies
    roleLatencies = make(map[string][]float64)
    roleLatencyMu.Unlock()
    t.Cleanup(func() {
        roleLatencyMu.Lock()
        roleLatencies = previousLatencies
        roleLatencyMu.Unlock()
    })
    primary := &mockProvider{name: "primary", healthy: false}
    fallback := &mockProvider{name: "fallback", healthy: true}
    s := newTestServer()
    s.pool.Register("primary", primary, config.BackendConfig{Enabled: true})
    s.pool.Register("fallback", fallback, config.BackendConfig{Enabled: true})
    s.cfg.Config.Roles = map[string]config.RoleConfig{"role:chat_default": {Primary: "primary/first", Fallback: "fallback/second"}}
    got, err := s.resolveRole(context.Background(), "role:chat_default")
    if err != nil || got.Qualified() != "fallback/second" {
        t.Fatalf("unhealthy primary selected: %+v, %v", got, err)
    }

    primary.healthy = true
    s.recordRoleLatency(config.ResolvedModel{Backend: "primary", Bare: "first"}, 9000)
    got, err = s.resolveRole(context.Background(), "role:chat_default")
    if err != nil || got.Qualified() != "fallback/second" {
        t.Fatalf("p99 TTFT unhealthy primary selected: %+v, %v", got, err)
    }
}

func TestResolveRoleSkipsRecentFailureAndFailsWhenAllCandidatesFailed(t *testing.T) {
    s := newTestServer()
    s.cfg.Config.Backends = map[string]config.BackendConfig{"cloud": {Enabled: true}}
    s.pool.Register("cloud", &mockProvider{name: "cloud", healthy: true}, config.BackendConfig{Enabled: true})
    s.cloudStrategy = router.NewCloudStrategy(config.CloudRoutingConfig{}, nil)
    s.cfg.Config.Roles = map[string]config.RoleConfig{
        "role:chat_default": {Primary: "cloud/primary", Fallback: "cloud/fallback"},
    }
    s.cloudStrategy.RecordRouteOutcome("cloud", "primary", false)
    got, err := s.resolveRole(context.Background(), "role:chat_default")
    if err != nil || got.Bare != "fallback" {
        t.Fatalf("recently failed primary was not skipped: %+v, %v", got, err)
    }

    s.cloudStrategy.RecordRouteOutcome("cloud", "fallback", false)
    _, err = s.resolveRole(context.Background(), "role:chat_default")
    if !errors.Is(err, errRoleCandidatesExhausted) {
        t.Fatalf("expected exhausted typed error, got %v", err)
    }
}

func TestResolveRoleEnforcesFinalCandidateAccess(t *testing.T) {
    s := newTestServer()
    s.cfg.Config.Backends = map[string]config.BackendConfig{"cloud": {Enabled: true}}
    provider := &healthOrderProvider{mockProvider: mockProvider{name: "cloud", healthy: true}}
    s.pool.Register("cloud", provider, config.BackendConfig{Enabled: true})
    s.cfg.Config.Roles = map[string]config.RoleConfig{
        "role:chat_default": {Primary: "cloud/allowed", Fallback: "cloud/denied"},
    }
    s.cloudStrategy = router.NewCloudStrategy(config.CloudRoutingConfig{}, nil)
    s.cloudStrategy.RecordRouteOutcome("cloud", "allowed", false)
    r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
    r = r.WithContext(middleware.ContextWithPrincipal(r.Context(), &middleware.Principal{KeyConfig: &config.AuthKeyConfig{AllowedModels: []string{"allowed"}}}))
    _, err := s.resolveRole(r.Context(), "role:chat_default")
    if !errors.Is(err, errRoleCandidatesExhausted) {
        t.Fatalf("denied candidate must not be selected, got %v", err)
    }
    if provider.healthCalls != 0 {
        t.Fatalf("denied candidate was health-probed %d times", provider.healthCalls)
    }
}

type healthOrderProvider struct {
    mockProvider
    healthCalls int
}

func (p *healthOrderProvider) HealthCheck(ctx context.Context) error {
    p.healthCalls++
    return p.mockProvider.HealthCheck(ctx)
}

func TestChatRoleResolvesQualifiedCandidateAndReturnsFinalModelHeader(t *testing.T) {
    primary := &mockProvider{name: "primary", healthy: true, chatErr: errors.New("primary unavailable")}
    fallback := &mockProvider{name: "fallback", healthy: true, chatResp: &adapter.ChatResponse{ID: "ok", Choices: []adapter.ChatChoice{{Message: map[string]any{"content": "done"}}}}}
    s := newTestServer()
    s.pool.Register("primary", primary, config.BackendConfig{Enabled: true})
    s.pool.Register("fallback", fallback, config.BackendConfig{Enabled: true})
    s.cfg.Config.Roles = map[string]config.RoleConfig{
        "role:chat_default": {Primary: "primary/first", Fallback: "fallback/second"},
    }
    entry := &store.RequestLog{}
    req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"role:chat_default","messages":[{"role":"user","content":"hello"}]}`))
    req = middleware.WithRequestLogContext(req, entry)
    rec := httptest.NewRecorder()
    s.handleChatCompletions(rec, req)
    if rec.Code != http.StatusOK {
        t.Fatalf("role request failed: %d %s", rec.Code, rec.Body.String())
    }
    if rec.Header().Get("X-Gateway-Model") != "fallback/second" {
        t.Fatalf("final model header = %q", rec.Header().Get("X-Gateway-Model"))
    }
    if entry.Role != "role:chat_default" || entry.RolePrimary != "primary/first" || entry.FinalModel != "fallback/second" || !entry.FallbackUsed {
        t.Fatalf("role audit evidence incomplete: %+v", entry)
    }
}

func TestChatRoleIssueMLXCandidateUsesConfiguredLocalProvider(t *testing.T) {
    primary := &sequenceChatProvider{mockProvider: mockProvider{name: "fusion-mlx", healthy: true}, contents: []string{"done"}}
    s := newTestServer()
    backend := config.BackendConfig{Type: "fusion-mlx", Enabled: true}
    s.pool.Register("fusion-mlx", primary, backend)
    s.cfg.Config.Backends = map[string]config.BackendConfig{"fusion-mlx": backend}
    s.cfg.Config.Roles = map[string]config.RoleConfig{
        "role:editor_json": {Primary: "mlx-community/Qwen3-32B-4bit"},
    }
    req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"role:editor_json","messages":[]}`))
    rec := httptest.NewRecorder()
    s.handleChatCompletions(rec, req)
    if rec.Code != http.StatusOK || primary.attempts != 1 {
        t.Fatalf("issue-compatible local role = %d attempts=%d body=%s", rec.Code, primary.attempts, rec.Body.String())
    }
    if primary.requests[0].Model != "mlx-community/Qwen3-32B-4bit" || rec.Header().Get("X-Gateway-Model") != "fusion-mlx/mlx-community/Qwen3-32B-4bit" {
        t.Fatalf("local role model = %q header=%q", primary.requests[0].Model, rec.Header().Get("X-Gateway-Model"))
    }
}

func TestDirectModelCompatibilityLogsDeprecationWarning(t *testing.T) {
    var logs strings.Builder
    previous := slog.Default()
    slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
    t.Cleanup(func() { slog.SetDefault(previous) })
    provider := &mockProvider{name: "test-cloud", healthy: true, chatResp: &adapter.ChatResponse{ID: "ok", Choices: []adapter.ChatChoice{{Message: map[string]any{"content": "done"}}}}}
    s := newTestServerWithProvider("test-cloud", provider)
    s.router.SetLocalReady(false)
    req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-4","messages":[]}`))
    rec := httptest.NewRecorder()
    s.handleChatCompletions(rec, req)
    if rec.Code != http.StatusOK {
        t.Fatalf("direct model compatibility = %d %s", rec.Code, rec.Body.String())
    }
    if !strings.Contains(logs.String(), "direct model name is deprecated") || !strings.Contains(logs.String(), "model=gpt-4") {
        t.Fatalf("direct model warning missing: %s", logs.String())
    }
}

func TestDirectModelPreservesLegacyCloudBackendAccess(t *testing.T) {
    tests := []string{"test-cloud/gpt-4"}
    for _, model := range tests {
        t.Run(model, func(t *testing.T) {
            provider := &mockProvider{name: "test-cloud", healthy: true, chatResp: &adapter.ChatResponse{ID: "ok", Choices: []adapter.ChatChoice{{Message: map[string]any{"content": "done"}}}}}
            s := newTestServerWithProvider("test-cloud", provider)
            s.cfg.Config.Backends = map[string]config.BackendConfig{
                "test-cloud": {Type: "openai-compatible", Enabled: true},
                "other-cloud": {Type: "openai-compatible", Enabled: true},
            }
            s.pool.Register("test-cloud", provider, config.BackendConfig{Type: "openai-compatible", BaseURL: "https://cloud.invalid", Enabled: true})
            s.pool.Register("other-cloud", &mockProvider{name: "other-cloud", healthy: true}, config.BackendConfig{Type: "openai-compatible", BaseURL: "https://other.invalid", Enabled: true})
            s.cfg.Config.Models.Supply = map[string][]string{"gpt-4": {"other-cloud"}}
            s.router.SetLocalReady(false)
            req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"`+model+`","messages":[]}`))
            req = req.WithContext(middleware.ContextWithPrincipal(req.Context(), &middleware.Principal{KeyConfig: &config.AuthKeyConfig{AllowedBackends: []string{"cloud"}}}))
            rec := httptest.NewRecorder()
            s.handleChatCompletions(rec, req)
            if rec.Code != http.StatusOK {
                t.Fatalf("legacy cloud route-class access = %d body=%s", rec.Code, rec.Body.String())
            }
        })
    }
}

func TestAnthropicRoleTransportFailureUsesFallback(t *testing.T) {
    primary := &mockProvider{name: "primary", healthy: true, chatErr: errors.New("primary unavailable")}
    fallback := &mockProvider{name: "fallback", healthy: true, chatResp: &adapter.ChatResponse{ID: "ok", Choices: []adapter.ChatChoice{{FinishReason: "stop", Message: map[string]any{"role": "assistant", "content": "done"}}}}}
    s := newTestServer()
    s.cfg.Config.Routing.Mode = "cloud"
    s.pool.Register("primary", primary, config.BackendConfig{Type: "openai-compatible", Enabled: true})
    s.pool.Register("fallback", fallback, config.BackendConfig{Type: "openai-compatible", Enabled: true})
    s.cfg.Config.Backends = map[string]config.BackendConfig{
        "primary": {Type: "openai-compatible", Enabled: true},
        "fallback": {Type: "openai-compatible", Enabled: true},
    }
    s.cfg.Config.Roles = map[string]config.RoleConfig{"role:chat_default": {Primary: "primary/first", Fallback: "fallback/second"}}
    entry := &store.RequestLog{}
    req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"role:chat_default","max_tokens":32,"messages":[{"role":"user","content":"hello"}]}`))
    req = middleware.WithRequestLogContext(req, entry)
    req = req.WithContext(config.WithSnapshot(req.Context(), s.cfg))
    rec := httptest.NewRecorder()
    s.handleAnthropicMessages(rec, req)
    if rec.Code != http.StatusOK {
        t.Fatalf("anthropic role fallback = %d %s", rec.Code, rec.Body.String())
    }
    if rec.Header().Get("X-Gateway-Model") != "fallback/second" || !entry.FallbackUsed {
        t.Fatalf("anthropic fallback evidence header=%q entry=%+v", rec.Header().Get("X-Gateway-Model"), entry)
    }
}

type roleNativeMessagesProvider struct {
    mockProvider
    streamErr error
    streamCalls int
    models []string
}

func (p *roleNativeMessagesProvider) Messages(context.Context, *adapter.AnthropicRequest) (*adapter.AnthropicResponse, error) {
    return nil, errors.New("non-stream native Messages must not bypass stream aggregation")
}

func (p *roleNativeMessagesProvider) StreamMessages(_ context.Context, req *adapter.AnthropicRequest) (<-chan adapter.AnthropicStreamEvent, error) {
    p.streamCalls++
    p.models = append(p.models, req.Model)
    if p.streamErr != nil {
        return nil, p.streamErr
    }
    ch := make(chan adapter.AnthropicStreamEvent, 6)
    ch <- adapter.AnthropicStreamEvent{Type: "message_start", Message: &adapter.AnthropicResponse{ID: "msg_native", Role: "assistant", Model: req.Model}}
    ch <- adapter.AnthropicStreamEvent{Type: "content_block_start", Index: 0, ContentBlock: &adapter.AnthropicContentBlock{Type: "text"}}
    delta, _ := json.Marshal(map[string]any{"type": "text_delta", "text": "native fallback"})
    ch <- adapter.AnthropicStreamEvent{Type: "content_block_delta", Index: 0, Delta: delta}
    ch <- adapter.AnthropicStreamEvent{Type: "content_block_stop", Index: 0}
    ch <- adapter.AnthropicStreamEvent{Type: "message_delta", StopReason: "end_turn"}
    ch <- adapter.AnthropicStreamEvent{Type: "message_stop"}
    close(ch)
    return ch, nil
}

func TestAnthropicNativeRoleTransportFailureUsesNativeFallback(t *testing.T) {
    primary := &roleNativeMessagesProvider{mockProvider: mockProvider{name: "primary", healthy: true}, streamErr: errors.New("native transport failed")}
    fallback := &roleNativeMessagesProvider{mockProvider: mockProvider{name: "fallback", healthy: true}}
    s := newTestServer()
    s.cfg.Config.Routing.Mode = "cloud"
    s.pool.Register("primary", primary, config.BackendConfig{Type: "anthropic", Enabled: true})
    s.pool.Register("fallback", fallback, config.BackendConfig{Type: "anthropic", Enabled: true})
    s.cfg.Config.Backends = map[string]config.BackendConfig{
        "primary": {Type: "anthropic", Enabled: true},
        "fallback": {Type: "anthropic", Enabled: true},
    }
    s.cfg.Config.Roles = map[string]config.RoleConfig{"role:chat_default": {Primary: "primary/first", Fallback: "fallback/second"}}
    entry := &store.RequestLog{}
    req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"role:chat_default","max_tokens":32,"messages":[{"role":"user","content":"hello"}]}`))
    req = middleware.WithRequestLogContext(req, entry)
    req = req.WithContext(config.WithSnapshot(req.Context(), s.cfg))
    rec := httptest.NewRecorder()
    s.handleAnthropicMessages(rec, req)
    if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "native fallback") {
        t.Fatalf("native role fallback = %d %s", rec.Code, rec.Body.String())
    }
    if primary.streamCalls != 1 || fallback.streamCalls != 1 || len(fallback.models) != 1 || fallback.models[0] != "second" {
        t.Fatalf("native fallback calls primary=%d fallback=%d models=%v", primary.streamCalls, fallback.streamCalls, fallback.models)
    }
    if rec.Header().Get("X-Gateway-Model") != "fallback/second" || !entry.FallbackUsed {
        t.Fatalf("native fallback evidence header=%q entry=%+v", rec.Header().Get("X-Gateway-Model"), entry)
    }
}

func TestChatRolePreservesPrivacyPIIBudgetAndBackendAccess(t *testing.T) {
    newRoleServer := func() (*Server, *sequenceChatProvider, *sequenceChatProvider) {
        primary := &sequenceChatProvider{mockProvider: mockProvider{name: "cloud", healthy: true}, contents: []string{"ok"}}
        fallback := &sequenceChatProvider{mockProvider: mockProvider{name: "fusion-mlx", healthy: true}, contents: []string{"ok"}}
        s := newTestServer()
        s.pool.Register("cloud", primary, config.BackendConfig{Type: "openai-compatible", Enabled: true})
        s.pool.Register("fusion-mlx", fallback, config.BackendConfig{Type: "fusion-mlx", Enabled: true})
        s.cfg.Config.Roles = map[string]config.RoleConfig{"role:chat_default": {Primary: "cloud/first", Fallback: "fusion-mlx/second"}}
        s.cfg.Config.Routing.PrivacyConstraints.Enabled = true
        return s, primary, fallback
    }
    t.Run("privacy", func(t *testing.T) {
        s, primary, fallback := newRoleServer()
        req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"role:chat_default","messages":[]}`))
        req = req.WithContext(config.WithSnapshot(req.Context(), s.cfg))
        req = req.WithContext(router.WithPrivacyPin(req.Context(), true, false))
        rec := httptest.NewRecorder()
        s.handleChatCompletions(rec, req)
        if rec.Code != http.StatusOK || primary.attempts != 0 || fallback.attempts != 1 {
            t.Fatalf("privacy role selection = %d primary=%d fallback=%d", rec.Code, primary.attempts, fallback.attempts)
        }
    })
    t.Run("pii", func(t *testing.T) {
        s, primary, fallback := newRoleServer()
        s.piiMiddleware = middleware.NewPIIMiddleware(config.PIIConfig{Enabled: true, Action: "deny"})
        req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"role:chat_default","messages":[{"role":"user","content":"user@example.com"}]}`))
        rec := httptest.NewRecorder()
        s.handleChatCompletions(rec, req)
        if rec.Code != http.StatusBadRequest || primary.attempts+fallback.attempts != 0 {
            t.Fatalf("PII role request = %d attempts=%d", rec.Code, primary.attempts+fallback.attempts)
        }
    })
    t.Run("token budget", func(t *testing.T) {
        s, primary, fallback := newRoleServer()
        s.cfg.Config.Routing.TokenThreshold = 1
        req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"role:chat_default","messages":[{"role":"user","content":"a long prompt that must retain ordinary routing token-budget behavior"}]}`))
        rec := httptest.NewRecorder()
        s.handleChatCompletions(rec, req)
        if rec.Code != http.StatusOK || primary.attempts != 1 || fallback.attempts != 0 {
            t.Fatalf("role token-budget routing = %d primary=%d fallback=%d", rec.Code, primary.attempts, fallback.attempts)
        }
    })
    t.Run("backend access", func(t *testing.T) {
        s, primary, fallback := newRoleServer()
        req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"role:chat_default","messages":[]}`))
        req = req.WithContext(middleware.ContextWithPrincipal(req.Context(), &middleware.Principal{KeyConfig: &config.AuthKeyConfig{AllowedBackends: []string{"fusion-mlx"}}}))
        rec := httptest.NewRecorder()
        s.handleChatCompletions(rec, req)
        if rec.Code != http.StatusOK || primary.attempts != 0 || fallback.attempts != 1 {
            t.Fatalf("backend-access role selection = %d primary=%d fallback=%d", rec.Code, primary.attempts, fallback.attempts)
        }
    })
}

func TestChatRoleShellTenantCannotSelectDisallowedCandidate(t *testing.T) {
    primary := &sequenceChatProvider{mockProvider: mockProvider{name: "cloud", healthy: true}, contents: []string{"must not run"}}
    fallback := &sequenceChatProvider{mockProvider: mockProvider{name: "fusion-mlx", healthy: true}, contents: []string{"allowed"}}
    s := newTestServer()
    s.pool.Register("cloud", primary, config.BackendConfig{Type: "openai-compatible", BaseURL: "https://cloud.invalid", Enabled: true})
    s.pool.Register("fusion-mlx", fallback, config.BackendConfig{Type: "fusion-mlx", Enabled: true})
    s.cfg.Config.Roles = map[string]config.RoleConfig{"role:chat_default": {Primary: "cloud/first", Fallback: "fusion-mlx/second"}}
    s.initModelPolicyStore()
    if err := s.modelPolicies.SetPolicy("local", modelpolicy.Policy{UserAllowlist: []string{"role:chat_default", "second"}}); err != nil {
        t.Fatal(err)
    }
    req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"role:chat_default","messages":[]}`))
    req = req.WithContext(withShellClaims(req.Context(), shell.SessionClaims{Sub: "user-1", TenantID: "local"}))
    var logs strings.Builder
    previous := slog.Default()
    slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
    t.Cleanup(func() { slog.SetDefault(previous) })
    rec := httptest.NewRecorder()
    s.handleChatCompletions(rec, req)
    if rec.Code != http.StatusOK || primary.attempts != 0 || fallback.attempts != 1 {
        t.Fatalf("shell role tenant policy = %d primary=%d fallback=%d body=%s logs=%s", rec.Code, primary.attempts, fallback.attempts, rec.Body.String(), logs.String())
    }
}

func TestChatUnknownRoleFailsTypedBeforeProviderDispatch(t *testing.T) {
    s := newTestServerWithProvider("test-cloud", &mockProvider{name: "test-cloud", healthy: true})
    req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"role:missing","messages":[]}`))
    rec := httptest.NewRecorder()
    s.handleChatCompletions(rec, req)
    if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "unknown_role") {
        t.Fatalf("unknown role response = %d %s", rec.Code, rec.Body.String())
    }
}

func TestAnthropicRoleResolvesBeforeAllowlistAndRouting(t *testing.T) {
    provider := &mockProvider{name: "cloud", healthy: true, chatResp: &adapter.ChatResponse{ID: "ok", Choices: []adapter.ChatChoice{{FinishReason: "stop", Message: map[string]any{"role": "assistant", "content": "done"}}}}}
    s := newTestServer()
    s.cfg.Config.Routing.Mode = "cloud"
    s.pool.Register("cloud", provider, config.BackendConfig{Type: "openai-compatible", Enabled: true})
    s.cfg.Config.Backends = map[string]config.BackendConfig{"cloud": {Type: "openai-compatible", Enabled: true}}
    s.cfg.Config.Roles = map[string]config.RoleConfig{"role:chat_default": {Primary: "cloud/selected"}}
    req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"role:chat_default","max_tokens":32,"messages":[{"role":"user","content":"hello"}]}`))
    req = req.WithContext(config.WithSnapshot(req.Context(), s.cfg))
    req = req.WithContext(middleware.ContextWithPrincipal(req.Context(), &middleware.Principal{KeyConfig: &config.AuthKeyConfig{AllowedModels: []string{"selected"}}}))
    rec := httptest.NewRecorder()
    s.handleAnthropicMessages(rec, req)
    if rec.Code != http.StatusOK {
        t.Fatalf("anthropic role request = %d %s", rec.Code, rec.Body.String())
    }
    if rec.Header().Get("X-Gateway-Model") != "cloud/selected" {
        t.Fatalf("anthropic final model header = %q", rec.Header().Get("X-Gateway-Model"))
    }
}

func TestChatRoleRuntimeExhaustionReturnsTypedError(t *testing.T) {
    primary := &mockProvider{name: "primary", healthy: true, chatErr: errors.New("primary unavailable")}
    fallback := &mockProvider{name: "fallback", healthy: true, chatErr: errors.New("fallback unavailable")}
    s := newTestServer()
    s.pool.Register("primary", primary, config.BackendConfig{Enabled: true})
    s.pool.Register("fallback", fallback, config.BackendConfig{Enabled: true})
    s.cfg.Config.Roles = map[string]config.RoleConfig{"role:chat_default": {Primary: "primary/first", Fallback: "fallback/second"}}
    req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"role:chat_default","messages":[]}`))
    rec := httptest.NewRecorder()
    s.handleChatCompletions(rec, req)
    if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "role_candidates_exhausted") {
        t.Fatalf("runtime role exhaustion = %d %s", rec.Code, rec.Body.String())
    }
}

func TestModelCapabilitiesRejectMutation(t *testing.T) {
    s := newTestServerWithProvider("test-cloud", &mockProvider{name: "test-cloud", healthy: true})
    req := httptest.NewRequest(http.MethodDelete, "/v1/models/test-cloud/gpt-4/capabilities", nil)
    rec := httptest.NewRecorder()
    s.handleModelLoadUnload(rec, req)
    if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != http.MethodGet {
        t.Fatalf("capability mutation = %d Allow=%q body=%s", rec.Code, rec.Header().Get("Allow"), rec.Body.String())
    }
}

func TestModelCapabilitiesAreReadOnlyAndDoNotClaimXGrammarWithoutProof(t *testing.T) {    s := newTestServerWithProvider("test-cloud", &mockProvider{name: "test-cloud", healthy: true})
    s.cfg.Config.ModelCapabilities = map[string]config.ModelCapabilityConfig{
        "test-cloud/gpt-4": {SupportsJSONObject: true, StructuredOutputBackend: "prompt_only"},
    }
    req := httptest.NewRequest(http.MethodGet, "/v1/models/test-cloud/gpt-4/capabilities", nil)
    rec := httptest.NewRecorder()
    s.handleModelLoadUnload(rec, req)
    if rec.Code != http.StatusOK {
        t.Fatalf("capability endpoint = %d %s", rec.Code, rec.Body.String())
    }
    var body map[string]any
    if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
        t.Fatal(err)
    }
    if body["structured_output_backend"] != "prompt_only" || body["supports_json_schema"] != false {
        t.Fatalf("unverified native capability claimed: %#v", body)
    }
}
