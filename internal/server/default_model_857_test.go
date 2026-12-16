package server

import (
    "context"
    "encoding/json"
    "errors"
    "net/http"
    "net/http/httptest"
    "reflect"
    "strings"
    "testing"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/adapter"
    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/router"
)

func Test857_DefaultModelPrefersRecentlySuccessfulSibling(t *testing.T) {
    s := newTestServer()
    t.Cleanup(s.shutdownCancel)
    s.cfg.Config.Routing.DefaultModel = "glm-5.3-flash"
    s.cfg.Config.Models.Aliases = map[string]string{
        "glm-5.3-flash": "removed/glm-5.3-flash",
        "baidu/glm-5.3-flash": "cloud-a/glm-5.3-flash",
        "dashscope/glm-5.3-flash": "cloud-b/glm-5.3-flash",
    }
    s.cfg.Config.Models.Supply = map[string][]string{
        "glm-5.3-flash": {"cloud-a", "cloud-b"},
    }
    s.cloudStrategy = router.NewCloudStrategy(config.CloudRoutingConfig{}, nil)
    s.cfg.Config.Backends = map[string]config.BackendConfig{}
    for _, name := range []string{"cloud-a", "cloud-b"} {
        be := config.BackendConfig{Enabled: true}
        s.cfg.Config.Backends[name] = be
        s.pool.Register(name, &mockProvider{name: name, healthy: true}, be)
    }
    s.cloudStrategy.RecordRouteOutcome("cloud-a", "glm-5.3-flash", false)
    s.cloudStrategy.RecordRouteOutcome("cloud-b", "glm-5.3-flash", true)

    resolved, err := s.resolveDefaultModel(context.Background())
    if err != nil {
        t.Fatalf("default model resolution failed: %v", err)
    }
    if resolved != "dashscope/glm-5.3-flash" {
        t.Fatalf("expected recently successful sibling, got %q", resolved)
    }
}

func Test857_DefaultModelDoesNotTreatProviderHealthAsRouteHealth(t *testing.T) {
    s := newTestServer()
    t.Cleanup(s.shutdownCancel)
    s.cfg.Config.Routing.DefaultModel = "glm-5.3-flash"
    s.cfg.Config.Models.Aliases = map[string]string{
        "glm-5.3-flash": "cloud-a/glm-5.3-flash",
        "dashscope/glm-5.3-flash": "cloud-b/glm-5.3-flash",
    }
    s.cfg.Config.Models.Supply = map[string][]string{"glm-5.3-flash": {"cloud-a", "cloud-b"}}
    s.cloudStrategy = router.NewCloudStrategy(config.CloudRoutingConfig{}, nil)
    s.cfg.Config.Backends = map[string]config.BackendConfig{}
    for _, name := range []string{"cloud-a", "cloud-b"} {
        be := config.BackendConfig{Enabled: true}
        s.cfg.Config.Backends[name] = be
        s.pool.Register(name, &mockProvider{name: name, healthy: true}, be)
    }
    s.cloudStrategy.RecordRouteOutcome("cloud-a", "glm-5.3-flash", false)
    s.cloudStrategy.RecordRouteOutcome("cloud-b", "glm-5.3-flash", false)

    resolved, err := s.resolveDefaultModel(context.Background())
    if err == nil || resolved != "" {
        t.Fatalf("expected explicit no-healthy-route error, got model=%q error=%v", resolved, err)
    }
}

func Test857_RecentSuccessExpires(t *testing.T) {
    previous := recentRouteSuccessWindow
    recentRouteSuccessWindow = 10 * time.Millisecond
    t.Cleanup(func() { recentRouteSuccessWindow = previous })
    s := newTestServer()
    t.Cleanup(s.shutdownCancel)
    s.cfg.Config.Routing.DefaultModel = "flash"
    s.cfg.Config.Models.Aliases = map[string]string{"flash": "removed/flash", "healthy": "cloud-a/flash"}
    s.cfg.Config.Models.Supply = map[string][]string{"flash": {"cloud-a", "cloud-b"}}
    s.cloudStrategy = router.NewCloudStrategy(config.CloudRoutingConfig{}, nil)
    s.cfg.Config.Backends = map[string]config.BackendConfig{"cloud-a": {Enabled: true}, "cloud-b": {Enabled: true}}
    for _, name := range []string{"cloud-a", "cloud-b"} {
        s.pool.Register(name, &mockProvider{name: name}, config.BackendConfig{Enabled: true})
    }
    s.cloudStrategy.RecordRouteOutcome("cloud-a", "flash", true)
    time.Sleep(20 * time.Millisecond)

    resolved, err := s.resolveDefaultModel(context.Background())
    if err != nil || resolved != "flash" {
        t.Fatalf("expired evidence must preserve the configured default, got model=%q error=%v", resolved, err)
    }
}

func Test857_HealthySiblingOutranksAvailableUnverifiedDefault(t *testing.T) {
    s := newTestServer()
    t.Cleanup(s.shutdownCancel)
    s.cfg.Config.Routing.DefaultModel = "flash"
    s.cfg.Config.Models.Aliases = map[string]string{"flash": "cloud-a/flash", "healthy": "cloud-b/flash"}
    s.cfg.Config.Models.Supply = map[string][]string{"flash": {"cloud-a", "cloud-b"}}
    s.cloudStrategy = router.NewCloudStrategy(config.CloudRoutingConfig{}, nil)
    s.cfg.Config.Backends = map[string]config.BackendConfig{"cloud-a": {Enabled: true}, "cloud-b": {Enabled: true}}
    for _, name := range []string{"cloud-a", "cloud-b"} {
        s.pool.Register(name, &mockProvider{name: name}, config.BackendConfig{Enabled: true})
    }
    s.cloudStrategy.RecordRouteOutcome("cloud-b", "flash", true)

    resolved, err := s.resolveDefaultModel(context.Background())
    if err != nil || resolved != "healthy" {
        t.Fatalf("recently verified sibling must outrank unverified default, got model=%q error=%v", resolved, err)
    }
}

func Test857_NoRecentEvidencePreservesDefault(t *testing.T) {
    s := newTestServer()
    t.Cleanup(s.shutdownCancel)
    s.cfg.Config.Routing.DefaultModel = "flash"
    s.cfg.Config.Models.Aliases = map[string]string{"flash": "removed/flash", "candidate": "cloud-a/flash"}
    s.cfg.Config.Models.Supply = map[string][]string{"flash": {"removed", "cloud-a"}}
    s.cloudStrategy = router.NewCloudStrategy(config.CloudRoutingConfig{}, nil)
    s.pool.Register("cloud-a", &mockProvider{name: "cloud-a"}, config.BackendConfig{Enabled: true})

    resolved, err := s.resolveDefaultModel(context.Background())
    if err != nil || resolved != "flash" {
        t.Fatalf("no evidence must preserve configured default, got model=%q error=%v", resolved, err)
    }
}

func Test857_EmptyModelRequestUsesRecentlyHealthySibling(t *testing.T) {
    s := newTestServer()
    t.Cleanup(s.shutdownCancel)
    s.cfg.Config.Routing.DefaultModel = "flash"
    s.cfg.Config.Routing.CloudModels = []string{"flash"}
    s.cfg.Config.Routing.Mode = "cloud"
    s.cfg.Config.Models.Aliases = map[string]string{"flash": "cloud-a/flash", "healthy": "cloud-b/flash"}
    s.cfg.Config.Models.Supply = map[string][]string{"flash": {"cloud-a", "cloud-b"}}
    s.cloudStrategy = router.NewCloudStrategy(config.CloudRoutingConfig{}, nil)
    s.cfg.Config.Backends = map[string]config.BackendConfig{}
    for _, name := range []string{"cloud-a", "cloud-b"} {
        be := config.BackendConfig{Type: "openai-compatible", Enabled: true}
        s.cfg.Config.Backends[name] = be
        s.pool.Register(name, &mockProvider{name: name, healthy: true, chatResp: &adapter.ChatResponse{ID: name}}, be)
    }
    s.cloudStrategy.RecordRouteOutcome("cloud-a", "flash", false)
    s.cloudStrategy.RecordRouteOutcome("cloud-b", "flash", true)
    req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"messages":[{"role":"user","content":"hello"}]}`))
    req = req.WithContext(config.WithSnapshot(req.Context(), s.cfg))
    rec := httptest.NewRecorder()
    s.handleChatCompletions(rec, req)
    if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"id":"cloud-b"`) {
        t.Fatalf("empty model must reach recent healthy sibling, status=%d body=%s", rec.Code, rec.Body.String())
    }
}

func Test857_CloudMappingPreservesCanonicalRouteHealthModel(t *testing.T) {
    s := newTestServer()
    t.Cleanup(s.shutdownCancel)
    s.cfg.Config.Models.Aliases = map[string]string{"flash": "cloud-a/flash"}
    s.cfg.Config.Routing.Fallback.Enabled = true
    s.cfg.Config.Routing.Fallback.ModelMapping = map[string]string{"flash": "upstream-v2"}
    s.pool.Register("cloud-a", &mockProvider{name: "cloud-a"}, config.BackendConfig{Enabled: true})
    req := &adapter.ChatRequest{Model: "flash"}
    provider := s.resolveCloudProvider(&router.RouteDecision{Backend: router.CloudBackend, CloudTarget: "cloud-a"}, req, nil)
    if provider == nil || req.Model != "upstream-v2" || req.RouteHealthModel != "flash" {
        t.Fatalf("mapping lost canonical model: model=%q health_model=%q", req.Model, req.RouteHealthModel)
    }
}

func Test857_AnthropicBridgePreservesCanonicalRouteHealthModel(t *testing.T) {
    s := newTestServer()
    t.Cleanup(s.shutdownCancel)
    s.cfg.Config.Routing.Mode = "cloud"
    s.cfg.Config.Routing.CloudModels = []string{"flash"}
    s.cfg.Config.Models.Aliases = map[string]string{"flash": "cloud-a/flash"}
    s.cfg.Config.Routing.Fallback.Enabled = true
    s.cfg.Config.Routing.Fallback.ModelMapping = map[string]string{"flash": "upstream-v2"}
    provider := &modelRecordingProvider{mockProvider: mockProvider{
        name: "cloud-a",
        chatResp: &adapter.ChatResponse{Choices: []adapter.ChatChoice{{
            FinishReason: "stop",
            Message: map[string]any{"role": "assistant", "content": "ok"},
        }}},
    }}
    s.pool.Register("cloud-a", adapter.WrapCloudTracking(provider), config.BackendConfig{Type: "openai-compatible", Enabled: true})
    s.cfg.Config.Backends = map[string]config.BackendConfig{"cloud-a": {Type: "openai-compatible", Enabled: true}}
    recorder := router.NewCloudStrategy(config.CloudRoutingConfig{}, nil)
    adapter.SetCloudOutcomeRecorder(recorder)
    t.Cleanup(func() { adapter.SetCloudOutcomeRecorder(nil) })
    req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"flash","max_tokens":32,"stream":false,"messages":[{"role":"user","content":"hello"}]}`))
    req = req.WithContext(config.WithSnapshot(req.Context(), s.cfg))
    rec := httptest.NewRecorder()
    s.handleAnthropicMessages(rec, req)
    if rec.Code != http.StatusOK {
        t.Fatalf("anthropic bridge request failed: status=%d body=%s", rec.Code, rec.Body.String())
    }
    if !recorder.RecentRouteSuccess("cloud-a", "flash", recentRouteSuccessWindow) {
        t.Fatal("anthropic bridge must record canonical route health key")
    }
    if recorder.RecentRouteSuccess("cloud-a", "upstream-v2", recentRouteSuccessWindow) {
        t.Fatal("anthropic bridge recorded upstream model instead of canonical model")
    }
}

func Test857_ExplicitAliasStillFailsVisible(t *testing.T) {
    s := newTestServer()
    t.Cleanup(s.shutdownCancel)
    s.cfg.Config.Models.Aliases = map[string]string{"flash": "removed/flash"}
    s.cfg.Config.Models.Supply = map[string][]string{"flash": {"cloud-a"}}
    s.pool.Register("cloud-a", &mockProvider{name: "cloud-a", chatResp: &adapter.ChatResponse{ID: "ok"}}, config.BackendConfig{Enabled: true})

    req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"flash","messages":[{"role":"user","content":"hello"}]}`))
    req = req.WithContext(config.WithSnapshot(req.Context(), s.cfg))
    rec := httptest.NewRecorder()
    s.handleChatCompletions(rec, req)
    if rec.Code != 503 {
        t.Fatalf("explicit alias must not be silently rewritten, got %d", rec.Code)
    }
}

func Test857_BareSupplyDefaultUsesHealthySibling(t *testing.T) {
    s := newTestServer()
    t.Cleanup(s.shutdownCancel)
    s.cfg.Config.Routing.DefaultModel = "flash"
    s.cfg.Config.Models.Aliases = map[string]string{"primary": "cloud-a/flash", "healthy": "cloud-b/flash"}
    s.cfg.Config.Models.Supply = map[string][]string{"flash": {"cloud-a", "cloud-b"}}
    s.cloudStrategy = router.NewCloudStrategy(config.CloudRoutingConfig{}, nil)
    s.pool.Register("cloud-a", &mockProvider{name: "cloud-a"}, config.BackendConfig{Enabled: true})
    s.pool.Register("cloud-b", &mockProvider{name: "cloud-b"}, config.BackendConfig{Enabled: true})
    s.cloudStrategy.RecordRouteOutcome("cloud-a", "flash", false)
    s.cloudStrategy.RecordRouteOutcome("cloud-b", "flash", true)

    resolved, err := s.resolveDefaultModel(context.Background())
    if err != nil || resolved != "healthy" {
        t.Fatalf("bare supply default must use healthy sibling, got model=%q error=%v", resolved, err)
    }
}

func Test857_UnknownBackendDefaultUsesHealthySibling(t *testing.T) {
    s := newTestServer()
    t.Cleanup(s.shutdownCancel)
    s.cfg.Config.Routing.DefaultModel = "flash"
    s.cfg.Config.Models.Aliases = map[string]string{"flash": "removed/flash", "healthy": "cloud-a/flash"}
    s.cfg.Config.Models.Supply = map[string][]string{"flash": {"removed", "cloud-a"}}
    s.cfg.Config.Backends = map[string]config.BackendConfig{"cloud-a": {Enabled: true}}
    s.cloudStrategy = router.NewCloudStrategy(config.CloudRoutingConfig{}, nil)
    s.pool.Register("cloud-a", &mockProvider{name: "cloud-a"}, config.BackendConfig{Enabled: true})
    s.cloudStrategy.RecordRouteOutcome("cloud-a", "flash", true)

    resolved, err := s.resolveDefaultModel(context.Background())
    if err != nil || resolved != "healthy" {
        t.Fatalf("unknown configured backend must allow healthy sibling, got model=%q error=%v", resolved, err)
    }
}

func Test857_SingleFailedRouteRejectsDefault(t *testing.T) {
    s := newTestServer()
    t.Cleanup(s.shutdownCancel)
    s.cfg.Config.Routing.DefaultModel = "flash"
    s.cfg.Config.Models.Aliases = map[string]string{"flash": "cloud-a/flash"}
    s.cfg.Config.Models.Supply = map[string][]string{"flash": {"cloud-a"}}
    s.cloudStrategy = router.NewCloudStrategy(config.CloudRoutingConfig{}, nil)
    s.pool.Register("cloud-a", &mockProvider{name: "cloud-a"}, config.BackendConfig{Enabled: true})
    s.cloudStrategy.RecordRouteOutcome("cloud-a", "flash", false)
    resolved, err := s.resolveDefaultModel(context.Background())
    if !errors.Is(err, errDefaultModelUnavailable) || resolved != "" {
        t.Fatalf("single recently failed route must return default_model_unavailable, got model=%q error=%v", resolved, err)
    }
}

func Test857_UnaliasedHealthySupplyOutranksFailedDefault(t *testing.T) {
    s := newTestServer()
    t.Cleanup(s.shutdownCancel)
    s.cfg.Config.Routing.DefaultModel = "cloud-a/flash"
    s.cfg.Config.Models.Supply = map[string][]string{"flash": {"cloud-a", "cloud-b"}}
    s.cfg.Config.Backends = map[string]config.BackendConfig{"cloud-a": {Enabled: true}, "cloud-b": {Enabled: true}}
    s.cloudStrategy = router.NewCloudStrategy(config.CloudRoutingConfig{}, nil)
    s.pool.Register("cloud-a", &mockProvider{name: "cloud-a"}, s.cfg.Config.Backends["cloud-a"])
    s.pool.Register("cloud-b", &mockProvider{name: "cloud-b"}, s.cfg.Config.Backends["cloud-b"])
    s.cloudStrategy.RecordRouteOutcome("cloud-a", "flash", false)
    s.cloudStrategy.RecordRouteOutcome("cloud-b", "flash", true)
    resolved, err := s.resolveDefaultModel(context.Background())
    if err != nil || resolved != "cloud-b/flash" {
        t.Fatalf("unaliased healthy route must be selected, got model=%q error=%v", resolved, err)
    }
}

func Test857_NoAliasFailureRejectsDefault(t *testing.T) {
    s := newTestServer()
    t.Cleanup(s.shutdownCancel)
    s.cfg.Config.Routing.DefaultModel = "cloud-a/flash"
    s.cfg.Config.Models.Supply = map[string][]string{"flash": {"cloud-a", "cloud-b"}}
    s.cfg.Config.Backends = map[string]config.BackendConfig{"cloud-a": {Enabled: true}, "cloud-b": {Enabled: true}}
    s.cloudStrategy = router.NewCloudStrategy(config.CloudRoutingConfig{}, nil)
    s.pool.Register("cloud-a", &mockProvider{name: "cloud-a"}, s.cfg.Config.Backends["cloud-a"])
    s.pool.Register("cloud-b", &mockProvider{name: "cloud-b"}, s.cfg.Config.Backends["cloud-b"])
    s.cloudStrategy.RecordRouteOutcome("cloud-a", "flash", false)
    s.cloudStrategy.RecordRouteOutcome("cloud-b", "flash", false)
    resolved, err := s.resolveDefaultModel(context.Background())
    if !errors.Is(err, errDefaultModelUnavailable) || resolved != "" {
        t.Fatalf("unaliased failed routes must return default_model_unavailable, got model=%q error=%v", resolved, err)
    }
}

func Test857_VendorSlashDefaultKeepsNamespace(t *testing.T) {
    s := newTestServer()
    t.Cleanup(s.shutdownCancel)
    s.cfg.Config.Routing.DefaultModel = "deepseek-ai/DeepSeek-V3"
    s.cfg.Config.Models.Supply = map[string][]string{"DeepSeek-V3": {"deepseek-ai", "cloud-a"}}
    s.cloudStrategy = router.NewCloudStrategy(config.CloudRoutingConfig{}, nil)
    s.pool.Register("cloud-a", &mockProvider{name: "cloud-a"}, config.BackendConfig{Enabled: true})
    s.pool.Register("deepseek-ai", &mockProvider{name: "deepseek-ai"}, config.BackendConfig{Enabled: true})
    s.cloudStrategy.RecordRouteOutcome("deepseek-ai", "DeepSeek-V3", true)
    s.cloudStrategy.RecordRouteOutcome("cloud-a", "DeepSeek-V3", true)
    resolved, err := s.resolveDefaultModel(context.Background())
    if err != nil || resolved != "deepseek-ai/DeepSeek-V3" {
        t.Fatalf("vendor namespace must remain intact, got model=%q error=%v", resolved, err)
    }
}

type defaultModelRecordingMessagesProvider struct {
    modelRecordingProvider
    lastAnthropicModel string
}

func (m *defaultModelRecordingMessagesProvider) Messages(_ context.Context, req *adapter.AnthropicRequest) (*adapter.AnthropicResponse, error) {
    m.lastAnthropicModel = req.Model
    return &adapter.AnthropicResponse{ID: "native-ok", Content: []adapter.AnthropicContentBlock{{Type: "text", Text: "ok"}}, StopReason: "end_turn"}, nil
}

func (m *defaultModelRecordingMessagesProvider) StreamMessages(_ context.Context, req *adapter.AnthropicRequest) (<-chan adapter.AnthropicStreamEvent, error) {
    m.lastAnthropicModel = req.Model
    ch := make(chan adapter.AnthropicStreamEvent)
    close(ch)
    return ch, nil
}

func new857EmptyModelServer(native bool) (*Server, *defaultModelRecordingMessagesProvider, *modelRecordingProvider) {
    s := newTestServer()
    s.cfg.Config.Routing.DefaultModel = "flash"
    s.cfg.Config.Routing.CloudModels = []string{"flash"}
    s.cfg.Config.Routing.Mode = "cloud"
    s.cfg.Config.Models.Aliases = map[string]string{"flash": "cloud-a/flash", "healthy": "cloud-b/flash"}
    s.cfg.Config.Models.Supply = map[string][]string{"flash": {"cloud-a", "cloud-b"}}
    s.cfg.Config.Backends = map[string]config.BackendConfig{}
    s.cloudStrategy = router.NewCloudStrategy(config.CloudRoutingConfig{}, nil)
    nativeProvider := &defaultModelRecordingMessagesProvider{}
    bridgeProvider := &modelRecordingProvider{mockProvider: mockProvider{name: "cloud-b", chatResp: &adapter.ChatResponse{ID: "bridge-ok", Choices: []adapter.ChatChoice{{FinishReason: "stop", Message: map[string]any{"role": "assistant", "content": "ok"}}}}}}
    nativeProvider.modelRecordingProvider = modelRecordingProvider{mockProvider: mockProvider{name: "cloud-b", chatResp: bridgeProvider.chatResp}}
    for _, name := range []string{"cloud-a", "cloud-b"} {
        be := config.BackendConfig{Type: "openai-compatible", Enabled: true}
        s.cfg.Config.Backends[name] = be
        if native && name == "cloud-b" {
            s.pool.Register(name, nativeProvider, be)
        } else {
            provider := &modelRecordingProvider{mockProvider: mockProvider{name: name, chatResp: bridgeProvider.chatResp}}
            if name == "cloud-b" {
                provider = bridgeProvider
            }
            s.pool.Register(name, provider, be)
        }
    }
    s.cloudStrategy.RecordRouteOutcome("cloud-a", "flash", false)
    s.cloudStrategy.RecordRouteOutcome("cloud-b", "flash", true)
    return s, nativeProvider, bridgeProvider
}

func Test857_EmptyModelAnthropicUsesHealthySibling(t *testing.T) {
    for _, native := range []bool{false, true} {
        name := "openai bridge"
        if native {
            name = "native messages"
        }
        t.Run(name, func(t *testing.T) {
            s, nativeProvider, bridgeProvider := new857EmptyModelServer(native)
            t.Cleanup(s.shutdownCancel)
            req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"max_tokens":32,"stream":false,"messages":[{"role":"user","content":"hello"}]}`))
            req = req.WithContext(config.WithSnapshot(req.Context(), s.cfg))
            rec := httptest.NewRecorder()
            s.handleAnthropicMessages(rec, req)
            if rec.Code != http.StatusOK {
                t.Fatalf("empty model request failed: status=%d body=%s", rec.Code, rec.Body.String())
            }
            selected := bridgeProvider.lastModel.Load()
            if native {
                selected = nativeProvider.lastAnthropicModel
            }
            if selected != "flash" {
                t.Fatalf("healthy sibling model = %v, want flash", selected)
            }
        })
    }
}

func Test857_EmptyModelChatRejectsRecentlyFailedRoutes(t *testing.T) {
    s, _, _ := new857EmptyModelServer(false)
    t.Cleanup(s.shutdownCancel)
    s.cloudStrategy.RecordRouteOutcome("cloud-b", "flash", false)
    req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"messages":[{"role":"user","content":"hello"}]}`))
    req = req.WithContext(config.WithSnapshot(req.Context(), s.cfg))
    rec := httptest.NewRecorder()
    s.handleChatCompletions(rec, req)
    if rec.Code != http.StatusServiceUnavailable {
        t.Fatalf("all recently failed routes must return 503, got %d body=%s", rec.Code, rec.Body.String())
    }
    var body struct {
        Error struct {
            Type string `json:"type"`
            Code string `json:"code"`
        } `json:"error"`
    }
    if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
        t.Fatal(err)
    }
    if body.Error.Type != "server_error" || body.Error.Code != "default_model_unavailable" {
        t.Fatalf("unexpected default-model error contract: %+v", body.Error)
    }
}

func Test857_EmptyModelAnthropicRejectsRecentlyFailedRoutes(t *testing.T) {
    for _, native := range []bool{false, true} {
        s, _, _ := new857EmptyModelServer(native)
        s.cloudStrategy.RecordRouteOutcome("cloud-b", "flash", false)
        req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"max_tokens":32,"stream":false,"messages":[{"role":"user","content":"hello"}]}`))
        req = req.WithContext(config.WithSnapshot(req.Context(), s.cfg))
        rec := httptest.NewRecorder()
        s.handleAnthropicMessages(rec, req)
        if rec.Code != http.StatusServiceUnavailable {
            t.Fatalf("native=%v: all recently failed routes must return 503, got %d body=%s", native, rec.Code, rec.Body.String())
        }
        if !strings.Contains(rec.Body.String(), `"code":"default_model_unavailable"`) {
            t.Fatalf("native=%v: unexpected error contract: %s", native, rec.Body.String())
        }
        s.shutdownCancel()
    }
}

func Test857_DefaultIdentityMatchesQualifiedModelResolution(t *testing.T) {
    backends := map[string]config.BackendConfig{
        "deepseek-ai": {Type: "openai-compatible", Enabled: true},
        "cloud-a": {Type: "openai-compatible", Enabled: true},
        "cloud-b": {Type: "openai-compatible", Enabled: true},
    }
    models := config.ModelsConfig{
        Aliases: map[string]string{"healthy": "cloud-b/deepseek-ai/DeepSeek-V3"},
        Supply: map[string][]string{"DeepSeek-V3": {"cloud-a", "cloud-b"}},
    }
    resolved := resolveDefaultTarget("deepseek-ai/DeepSeek-V3", models, backends)
    alias := resolveDefaultTarget("healthy", models, backends)
    if resolved.Bare != "DeepSeek-V3" || alias.Bare != "deepseek-ai/DeepSeek-V3" || resolved.Backend != "deepseek-ai" || alias.Backend != "cloud-b" {
        t.Fatalf("unexpected production identity: default=%+v alias=%+v", resolved, alias)
    }
    expectedDefault := config.ResolveModel("deepseek-ai/DeepSeek-V3", backends, models)
    expectedAlias := config.ResolveModel("healthy", backends, models)
    if !reflect.DeepEqual(resolved, expectedDefault) || !reflect.DeepEqual(alias, expectedAlias) {
        t.Fatalf("default identity diverged from ResolveModel: default=%+v/%+v alias=%+v/%+v", resolved, expectedDefault, alias, expectedAlias)
    }
    vendorModels := config.ModelsConfig{Supply: map[string][]string{"deepseek-ai/DeepSeek-V3": {"cloud-a", "cloud-b"}}}
    vendor := resolveDefaultTarget("deepseek-ai/DeepSeek-V3", vendorModels, backends)
    if vendor.Bare != "DeepSeek-V3" || vendor.Backend != "deepseek-ai" {
        t.Fatalf("configured vendor backend was not split: %+v", vendor)
    }
}

func Test857_DoesNotSwitchCloudDefaultToLocalProvider(t *testing.T) {
    s := newTestServer()
    t.Cleanup(s.shutdownCancel)
    s.cfg.Config.Routing.DefaultModel = "flash"
    s.cfg.Config.Models.Aliases = map[string]string{"flash": "removed/flash", "local": "fusion-mlx/flash", "candidate": "cloud-a/flash"}
    s.cfg.Config.Models.Supply = map[string][]string{"flash": {"removed", "fusion-mlx", "cloud-a"}}
    s.cfg.Config.Backends = map[string]config.BackendConfig{
        "fusion-mlx": {Type: "fusion-mlx", Enabled: true},
        "cloud-a": {Type: "openai-compatible", Enabled: true},
    }
    s.cloudStrategy = router.NewCloudStrategy(config.CloudRoutingConfig{}, nil)
    s.pool.Register("fusion-mlx", &mockProvider{name: "fusion-mlx"}, s.cfg.Config.Backends["fusion-mlx"])
    s.pool.Register("cloud-a", &mockProvider{name: "cloud-a"}, s.cfg.Config.Backends["cloud-a"])
    s.cloudStrategy.RecordRouteOutcome("fusion-mlx", "flash", true)

    resolved, err := s.resolveDefaultModel(context.Background())
    if err != nil || resolved != "flash" {
        t.Fatalf("cloud default must not switch to local provider, got model=%q error=%v", resolved, err)
    }
}
