package adapter

import (
    "bytes"
    "context"
    "encoding/json"
    "log/slog"
    "net/http"
    "net/http/httptest"
    "strings"
    "testing"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
)

func Test860_MLXReverseProxy_VerifiedTenantOverridesForgedHeaders(t *testing.T) {
    var captured http.Header
    upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        captured = r.Header.Clone()
        w.Header().Set("Content-Type", "text/event-stream")
        _, _ = w.Write([]byte("data: [DONE]\n\n"))
    }))
    defer upstream.Close()
    provider := NewFusionMLXProvider(config.BackendConfig{BaseURL: upstream.URL}, config.RoutingConfig{})
    req := httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions", strings.NewReader("media"))
    for _, header := range []string{"X-Tenant-Id", "X-Fusion-Tenant-ID", "X-Fusion-Tenant"} {
        req.Header.Set(header, "tenant-forged")
    }
    req.Header.Set("X-Fusion-Trace", "trace-media")
    ctx := WithTenant(WithFusionHeaders(req.Context(), req), "tenant-media")
    rec := httptest.NewRecorder()

    provider.ReverseProxy().ServeHTTP(rec, req.WithContext(ctx))

    if rec.Code != http.StatusOK {
        t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
    }
    for _, header := range []string{"X-Tenant-Id", "X-Fusion-Tenant-ID", "X-Fusion-Tenant"} {
        if got := captured.Get(header); got != "tenant-media" {
            t.Errorf("%s = %q, want tenant-media", header, got)
        }
    }
    if got := captured.Get("X-Fusion-Trace"); got != "trace-media" {
        t.Errorf("trace = %q, want trace-media", got)
    }
}

func Test860_ModelHubReverseProxy_VerifiedTenantOverridesForgedHeaders(t *testing.T) {
    var captured http.Header
    upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        captured = r.Header.Clone()
        w.WriteHeader(http.StatusNoContent)
    }))
    defer upstream.Close()
    provider := NewFusionModelHubProvider("hub", config.BackendConfig{BaseURL: upstream.URL})
    req := httptest.NewRequest(http.MethodGet, "/api/v1/models", nil)
    for _, header := range []string{"X-Tenant-Id", "X-Fusion-Tenant-ID", "X-Fusion-Tenant"} {
        req.Header.Set(header, "tenant-forged")
    }
    ctx := WithTenant(req.Context(), "tenant-hub")
    rec := httptest.NewRecorder()

    provider.ReverseProxy().ServeHTTP(rec, req.WithContext(ctx))

    for _, header := range []string{"X-Tenant-Id", "X-Fusion-Tenant-ID", "X-Fusion-Tenant"} {
        if got := captured.Get(header); got != "tenant-hub" {
            t.Errorf("%s = %q, want tenant-hub", header, got)
        }
    }
}

func Test860_InjectFusionHeaders_VerifiedTenantOverridesForgedHeaders(t *testing.T) {
    ctx := WithFusionHeaders(context.Background(), &http.Request{Header: http.Header{
        "X-Fusion-Trace": []string{"trace-860"},
    }})
    ctx = WithTenant(ctx, "tenant-verified")
    req, _ := http.NewRequest(http.MethodPost, "http://127.0.0.1:11434/v1/chat/completions", nil)
    for _, header := range []string{"X-Tenant-Id", "X-Fusion-Tenant-ID", "X-Fusion-Tenant"} {
        req.Header.Add(header, "tenant-forged")
    }

    InjectFusionHeaders(ctx, req)

    for _, header := range []string{"X-Tenant-Id", "X-Fusion-Tenant-ID", "X-Fusion-Tenant"} {
        if got := req.Header.Values(header); len(got) != 1 || got[0] != "tenant-verified" {
            t.Errorf("%s = %v, want one verified tenant", header, got)
        }
    }
}

func Test860_InjectFusionHeaders_MissingTenantStripsForgedHeaders(t *testing.T) {
    req, _ := http.NewRequest(http.MethodPost, "http://127.0.0.1:11434/v1/embeddings", nil)
    for _, header := range []string{"X-Tenant-Id", "X-Fusion-Tenant-ID", "X-Fusion-Tenant"} {
        req.Header.Add(header, "tenant-forged")
    }

    InjectFusionHeaders(context.Background(), req)

    for _, header := range []string{"X-Tenant-Id", "X-Fusion-Tenant-ID", "X-Fusion-Tenant"} {
        if got := req.Header.Values(header); len(got) != 0 {
            t.Errorf("%s = %v, want stripped without verified identity", header, got)
        }
    }
}

func Test860_InjectFusionHeaders_AuditMetadata(t *testing.T) {
    var logs bytes.Buffer
    previous := slog.Default()
    slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelInfo})))
    t.Cleanup(func() { slog.SetDefault(previous) })

    ctx := WithFusionHeaders(context.Background(), &http.Request{Header: http.Header{
        "X-Fusion-Trace": []string{"trace-860"},
    }})
    ctx = WithTenant(ctx, "tenant-verified")
    req, _ := http.NewRequest(http.MethodPost, "http://127.0.0.1:11434/v1/chat/completions?access_token=do-not-log", nil)

    InjectFusionHeaders(ctx, req)

    output := logs.String()
    for _, want := range []string{`"tenant_id":"tenant-verified"`, `"trace_id":"trace-860"`, `"target":"127.0.0.1:11434"`, `"path":"/v1/chat/completions"`} {
        if !strings.Contains(output, want) {
            t.Errorf("audit log missing %s: %s", want, output)
        }
    }
    if strings.Contains(output, "access_token") || strings.Contains(output, "do-not-log") {
        t.Fatalf("audit log contains URL query or credential: %s", output)
    }
}

func requireTenant860(t *testing.T, header http.Header, want string) {
    t.Helper()
    for _, name := range []string{"X-Tenant-Id", "X-Fusion-Tenant-ID", "X-Fusion-Tenant"} {
        if got := header.Get(name); got != want {
            t.Errorf("%s = %q, want %q", name, got, want)
        }
    }
}

func Test860_InjectFusionHeaders_AuditUsesSanitizedOutboundTraceFallback(t *testing.T) {
    var logs bytes.Buffer
    previous := slog.Default()
    slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelInfo})))
    t.Cleanup(func() { slog.SetDefault(previous) })
    req, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1:11432/svc/fusion-office/api/v1/decks", nil)
    req.Header.Set("X-Fusion-Trace", "trace-outbound")
    ctx := WithTenant(req.Context(), "tenant-office")

    InjectFusionHeaders(ctx, req)

    output := logs.String()
    if !strings.Contains(output, `"trace_id":"trace-outbound"`) {
        t.Fatalf("audit log lost sanitized outbound trace: %s", output)
    }
}

func Test860_FusionMLXListModels_PropagatesVerifiedTenantAndTrace(t *testing.T) {
    var captured http.Header
    upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        captured = r.Header.Clone()
        _, _ = w.Write([]byte(`{"data":[]}`))
    }))
    defer upstream.Close()
    provider := NewFusionMLXProvider(config.BackendConfig{BaseURL: upstream.URL}, config.RoutingConfig{})
    inbound := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
    inbound.Header.Set("X-Fusion-Trace", "trace-models")
    ctx := WithTenant(WithFusionHeaders(inbound.Context(), inbound), "tenant-models")

    if _, err := provider.ListModels(ctx); err != nil {
        t.Fatal(err)
    }

    requireTenant860(t, captured, "tenant-models")
    if got := captured.Get("X-Fusion-Trace"); got != "trace-models" {
        t.Errorf("trace = %q, want trace-models", got)
    }
}

func Test860_FusionMLXListModels_BackgroundDoesNotInventTenant(t *testing.T) {
    var captured http.Header
    upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        captured = r.Header.Clone()
        _, _ = w.Write([]byte(`{"data":[]}`))
    }))
    defer upstream.Close()
    provider := NewFusionMLXProvider(config.BackendConfig{BaseURL: upstream.URL}, config.RoutingConfig{})

    if _, err := provider.ListModels(context.Background()); err != nil {
        t.Fatal(err)
    }

    requireTenant860(t, captured, "")
}

func Test860_FusionMLXHealthDetail_PropagatesVerifiedTenant(t *testing.T) {
    var captured http.Header
    upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        captured = r.Header.Clone()
        _, _ = w.Write([]byte(`{"status":"ok","ready":true,"model_loaded":true,"loaded_models":[]}`))
    }))
    defer upstream.Close()
    provider := NewFusionMLXProvider(config.BackendConfig{BaseURL: upstream.URL}, config.RoutingConfig{})
    ctx := WithTenant(context.Background(), "tenant-health")

    detail := provider.HealthDetail(ctx)

    if detail.FetchError != nil {
        t.Fatal(detail.FetchError)
    }
    requireTenant860(t, captured, "tenant-health")
}

func Test860_OpenAICompatibleListModels_PropagatesVerifiedTenant(t *testing.T) {
    var captured http.Header
    upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        captured = r.Header.Clone()
        _, _ = w.Write([]byte(`{"data":[]}`))
    }))
    defer upstream.Close()
    provider := NewOpenAICompatibleProvider("openai", config.BackendConfig{BaseURL: upstream.URL})
    ctx := WithTenant(context.Background(), "tenant-openai-models")

    if _, err := provider.ListModels(ctx); err != nil {
        t.Fatal(err)
    }

    requireTenant860(t, captured, "tenant-openai-models")
}

func Test860_FusionKBListModels_PropagatesVerifiedTenant(t *testing.T) {
    var captured http.Header
    upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        captured = r.Header.Clone()
        _, _ = w.Write([]byte(`{"data":[]}`))
    }))
    defer upstream.Close()
    provider := NewFusionKBProvider("fusion-kb", config.BackendConfig{BaseURL: upstream.URL})
    ctx := WithTenant(context.Background(), "tenant-kb-models")

    if _, err := provider.ListModels(ctx); err != nil {
        t.Fatal(err)
    }

    requireTenant860(t, captured, "tenant-kb-models")
}

func Test860_OpenAICompatibleProvider_AllInferenceFamilies(t *testing.T) {
    var captured []http.Header
    upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        captured = append(captured, r.Header.Clone())
        switch r.URL.Path {
        case "/v1/chat/completions":
            var chat ChatRequest
            _ = json.NewDecoder(r.Body).Decode(&chat)
            if chat.Stream {
                w.Header().Set("Content-Type", "text/event-stream")
                _, _ = w.Write([]byte("data: [DONE]\n\n"))
                return
            }
            _, _ = w.Write([]byte(`{"id":"chat-860","choices":[]}`))
        case "/v1/embeddings":
            _, _ = w.Write([]byte(`{"data":[]}`))
        case "/v1/rerank":
            _, _ = w.Write([]byte(`{"results":[]}`))
        default:
            w.WriteHeader(http.StatusNotFound)
        }
    }))
    defer upstream.Close()
    provider := NewOpenAICompatibleProvider("openai", config.BackendConfig{BaseURL: upstream.URL})
    ctx := WithTenant(context.Background(), "tenant-openai")
    if _, err := provider.Chat(ctx, &ChatRequest{Model: "chat"}); err != nil {
        t.Fatal(err)
    }
    stream, err := provider.StreamChat(ctx, &ChatRequest{Model: "chat"})
    if err != nil {
        t.Fatal(err)
    }
    for range stream {
    }
    if _, err := provider.Embedding(ctx, &EmbeddingRequest{Model: "embed", Input: []string{"text"}}); err != nil {
        t.Fatal(err)
    }
    if _, err := provider.Rerank(ctx, &RerankRequest{Model: "rerank", Documents: []string{"text"}}); err != nil {
        t.Fatal(err)
    }
    if len(captured) != 4 {
        t.Fatalf("requests = %d, want 4", len(captured))
    }
    for _, header := range captured {
        requireTenant860(t, header, "tenant-openai")
    }
}

func Test860_AnthropicProvider_StreamAndNonStream(t *testing.T) {
    var captured []http.Header
    upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        captured = append(captured, r.Header.Clone())
        var req AnthropicRequest
        _ = json.NewDecoder(r.Body).Decode(&req)
        if req.Stream {
            w.Header().Set("Content-Type", "text/event-stream")
            _, _ = w.Write([]byte("data: {\"type\":\"message_stop\"}\n\n"))
            return
        }
        _, _ = w.Write([]byte(`{"id":"message-860","type":"message","role":"assistant","content":[],"stop_reason":"end_turn"}`))
    }))
    defer upstream.Close()
    provider := NewAnthropicProvider("anthropic", config.BackendConfig{BaseURL: upstream.URL})
    ctx := WithTenant(context.Background(), "tenant-anthropic")
    if _, err := provider.Chat(ctx, &ChatRequest{Model: "claude"}); err != nil {
        t.Fatal(err)
    }
    stream, err := provider.StreamChat(ctx, &ChatRequest{Model: "claude"})
    if err != nil {
        t.Fatal(err)
    }
    for range stream {
    }
    if len(captured) != 2 {
        t.Fatalf("requests = %d, want 2", len(captured))
    }
    for _, header := range captured {
        requireTenant860(t, header, "tenant-anthropic")
    }
}
