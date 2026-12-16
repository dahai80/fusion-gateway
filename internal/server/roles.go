package server

import (
    "context"
    "encoding/json"
    "errors"
    "fmt"
    "log/slog"
    "net/http"
    "sort"
    "strings"
    "sync"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/adapter"
    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/middleware"
    "github.com/fusion-gateway/fusion-gateway/internal/router"
)

var (
    errUnknownRole = errors.New("unknown role alias")
    errRoleCandidatesExhausted = errors.New("role has no eligible healthy candidates")
    roleLatencyMu sync.RWMutex
    roleLatencies = make(map[string][]float64)
)

const (
    roleLatencySampleLimit = 100
    roleTTFTUnhealthyMS = 8000
)

func roleLatencyKey(model config.ResolvedModel) string {
    return model.Backend + "/" + model.Bare
}

func (s *Server) recordRoleLatency(model config.ResolvedModel, ttftMS float64) {
    if model.Backend == "" || model.Bare == "" || ttftMS < 0 {
        return
    }
    key := roleLatencyKey(model)
    roleLatencyMu.Lock()
    samples := append(roleLatencies[key], ttftMS)
    if len(samples) > roleLatencySampleLimit {
        samples = append([]float64(nil), samples[len(samples)-roleLatencySampleLimit:]...)
    }
    roleLatencies[key] = samples
    roleLatencyMu.Unlock()
}

func roleTTFTP99(model config.ResolvedModel) float64 {
    roleLatencyMu.RLock()
    samples := append([]float64(nil), roleLatencies[roleLatencyKey(model)]...)
    roleLatencyMu.RUnlock()
    if len(samples) == 0 {
        return 0
    }
    sort.Float64s(samples)
    index := int(float64(len(samples)-1) * 0.99)
    return samples[index]
}

func roleProviderHealthy(ctx context.Context, provider adapter.Provider) bool {
    if ctx.Err() != nil {
        return false
    }
    healthCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
    defer cancel()
    return provider.HealthCheck(healthCtx) == nil
}


func writeRoleResolutionError(w http.ResponseWriter, err error) {
    code := "role_candidates_exhausted"
    status := http.StatusServiceUnavailable
    if errors.Is(err, errUnknownRole) {
        code = "unknown_role"
        status = http.StatusBadRequest
    }
    slog.Warn("role resolution failed", "code", code, "status", status)
    writeTypedGatewayError(w, status, code, err.Error())
}

func writeTypedGatewayError(w http.ResponseWriter, status int, code, message string) {
    w.Header().Set("Content-Type", "application/json")
    w.WriteHeader(status)
    _ = json.NewEncoder(w).Encode(map[string]any{
        "error": code,
        "type": "invalid_request_error",
        "code": code,
        "message": message,
    })
}

func (s *Server) resolveRole(ctx context.Context, model string) (config.ResolvedModel, error) {
    return s.resolveRoleAfter(ctx, model, "")
}

func (s *Server) resolveRoleAfter(ctx context.Context, model, attempted string) (config.ResolvedModel, error) {
    if !strings.HasPrefix(model, "role:") {
        slog.Warn("direct model name is deprecated; migrate to role aliases", "model", model)
        return s.resolveModelIdentity(model), nil
    }
    snap := s.snapshot()
    definition, ok := snap.Config.Roles[model]
    if !ok {
        slog.Warn("role alias rejected", "role", model, "reason", errUnknownRole)
        return config.ResolvedModel{}, fmt.Errorf("%w: %s", errUnknownRole, model)
    }
    candidates := []string{definition.Primary, definition.Fallback}
    if tenant := adapter.TenantFromContext(ctx); tenant != "" {
        if override := definition.Overrides[tenant]; override != "" {
            candidates = []string{override}
            slog.Info("authenticated tenant role override selected", "role", model, "tenant", tenant, "candidate", override)
        }
    }
    backends := snap.Config
    backends.Backends = make(map[string]config.BackendConfig, len(snap.Config.Backends)+1)
    for name, backend := range snap.Config.Backends {
        backends.Backends[name] = backend
    }
    for _, name := range s.pool.ListProviders() {
        if _, configured := backends.Backends[name]; !configured {
            backend := config.BackendConfig{Type: "openai-compatible", BaseURL: "https://unconfigured.invalid"}
            if s.pool.IsLocalProvider(name) {
                backend.Type = "fusion-mlx"
                backend.BaseURL = ""
            }
            backends.Backends[name] = backend
        }
    }
    for _, candidate := range candidates {
        if candidate == "" || candidate == attempted {
            continue
        }
        resolved := config.ResolveRoleCandidate(&backends, candidate)
        if resolved.Backend == "" {
            slog.Warn("role candidate rejected", "role", model, "candidate", candidate, "reason", "unqualified_model")
            continue
        }
        provider, available := s.pool.Get(resolved.Backend)
        if !available {
            slog.Warn("role candidate rejected", "role", model, "candidate", candidate, "reason", "backend_unavailable")
            continue
        }
        accessRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, "/v1/chat/completions", nil)
        if err != nil {
            return config.ResolvedModel{}, err
        }
        if !middleware.CheckModelAllowlist(accessRequest, resolved.Bare) || !middleware.CheckBackendAccess(accessRequest, resolved.Backend) {
            slog.Warn("role candidate rejected by authenticated access policy", "role", model, "candidate", candidate)
            continue
        }
        if claims := shellClaimsFrom(ctx); claims.Sub != "" {
            tenant := claims.TenantID
            if tenant == "" {
                tenant = "local"
            }
            if !s.modelPolicyAllowsModel(tenant, resolved.Bare) {
                slog.Warn("role candidate rejected by shell tenant model policy", "role", model, "candidate", candidate, "tenant", tenant)
                continue
            }
        }
        if !s.pool.IsLocalProvider(resolved.Backend) && !router.PrivacyCloudAllowed(ctx, config.GetSnapshot()) {
            slog.Warn("role candidate rejected by privacy routing", "role", model, "candidate", candidate)
            continue
        }
        if s.cloudStrategy != nil && s.cloudStrategy.RecentRouteFailure(resolved.Backend, resolved.Bare, recentRouteSuccessWindow) {
            slog.Warn("role candidate skipped after recent route failure", "role", model, "candidate", candidate)
            continue
        }
        if !roleProviderHealthy(ctx, provider) {
            slog.Warn("role candidate rejected by provider health check", "role", model, "candidate", candidate)
            continue
        }
        if p99 := roleTTFTP99(resolved); p99 > roleTTFTUnhealthyMS {
            slog.Warn("role candidate rejected by TTFT p99", "role", model, "candidate", candidate, "ttft_p99_ms", p99)
            continue
        }
        slog.Info("role alias resolved", "role", model, "final_model", candidate, "tenant", adapter.TenantFromContext(ctx))
        return resolved, nil
    }
    slog.Error("role alias exhausted", "role", model, "candidates", candidates)
    return config.ResolvedModel{}, fmt.Errorf("%w: %s", errRoleCandidatesExhausted, model)
}

type roleFailoverProvider struct {
    server *Server
    alias string
    current config.ResolvedModel
    provider adapter.Provider
    decision *router.RouteDecision
    writer http.ResponseWriter
    failed bool
}

func (p *roleFailoverProvider) Name() string {
    if p.provider == nil {
        return ""
    }
    return p.provider.Name()
}
func (p *roleFailoverProvider) HealthCheck(ctx context.Context) error { return p.provider.HealthCheck(ctx) }
func (p *roleFailoverProvider) ListModels(ctx context.Context) ([]adapter.ModelInfo, error) { return p.provider.ListModels(ctx) }
func (p *roleFailoverProvider) Embedding(ctx context.Context, req *adapter.EmbeddingRequest) (*adapter.EmbeddingResponse, error) {
    return p.provider.Embedding(ctx, req)
}
func (p *roleFailoverProvider) Rerank(ctx context.Context, req *adapter.RerankRequest) (*adapter.RerankResponse, error) {
    return p.provider.Rerank(ctx, req)
}

func (p *roleFailoverProvider) Chat(ctx context.Context, req *adapter.ChatRequest) (*adapter.ChatResponse, error) {
    resp, err := p.provider.Chat(ctx, req)
    if err == nil || ctx.Err() != nil || p.failed {
        return resp, err
    }
    if _, structured := ctx.Value(structuredAttemptContextKey{}).(*structuredAttemptBudget); structured && !consumeStructuredAttempt(ctx) {
        return nil, &StructuredOutputError{Raw: structuredLastRaw(ctx), Cause: errors.Join(err, errStructuredAttemptsExhausted)}
    }
    p.server.recordRoleOutcome(p.current, false)
    if nextErr := p.advance(ctx, req); nextErr != nil {
        return nil, errors.Join(errRoleCandidatesExhausted, err, nextErr)
    }
    resp, err = p.provider.Chat(ctx, req)
    if err != nil {
        p.server.recordRoleOutcome(p.current, false)
        if p.failed {
            return nil, errors.Join(errRoleCandidatesExhausted, err)
        }
    }
    return resp, err
}

func (p *roleFailoverProvider) advanceMessages(ctx context.Context, req *adapter.AnthropicRequest) error {
    if err := p.advance(ctx, nil); err != nil {
        return err
    }
    req.Model = p.current.Bare
    req.RouteHealthModel = p.current.Bare
    return nil
}

func (p *roleFailoverProvider) StreamChat(ctx context.Context, req *adapter.ChatRequest) (<-chan adapter.StreamChunk, error) {
    chunks, err := p.provider.StreamChat(ctx, req)
    if err == nil || ctx.Err() != nil || p.failed {
        return chunks, err
    }
    p.server.recordRoleOutcome(p.current, false)
    if nextErr := p.advance(ctx, req); nextErr != nil {
        return nil, errors.Join(errRoleCandidatesExhausted, err, nextErr)
    }
    return p.provider.StreamChat(ctx, req)
}

type roleNativeFailoverProvider struct {
    *roleFailoverProvider
}

func newRoleProvider(server *Server, alias string, current config.ResolvedModel, provider adapter.Provider, decision *router.RouteDecision, writer http.ResponseWriter) adapter.Provider {
    failover := &roleFailoverProvider{server: server, alias: alias, current: current, provider: provider, decision: decision, writer: writer}
    if resolveMessagesProvider(provider) != nil {
        slog.Info("role failover preserving native Anthropic protocol", "role", alias, "candidate", current.Qualified())
        return &roleNativeFailoverProvider{roleFailoverProvider: failover}
    }
    return failover
}

func (p *roleNativeFailoverProvider) Messages(ctx context.Context, req *adapter.AnthropicRequest) (*adapter.AnthropicResponse, error) {
    native := resolveMessagesProvider(p.provider)
    if native == nil {
        return nil, errors.New("current role candidate has no native Anthropic provider")
    }
    resp, err := native.Messages(ctx, req)
    if err == nil || ctx.Err() != nil || p.failed {
        return resp, err
    }
    p.server.recordRoleOutcome(p.current, false)
    if nextErr := p.advanceMessages(ctx, req); nextErr != nil {
        return nil, errors.Join(errRoleCandidatesExhausted, err, nextErr)
    }
    native = resolveMessagesProvider(p.provider)
    if native == nil {
        return nil, errors.New("fallback role candidate has no native Anthropic provider")
    }
    resp, err = native.Messages(ctx, req)
    if err != nil {
        p.server.recordRoleOutcome(p.current, false)
    }
    return resp, err
}

func (p *roleNativeFailoverProvider) StreamMessages(ctx context.Context, req *adapter.AnthropicRequest) (<-chan adapter.AnthropicStreamEvent, error) {
    native := resolveMessagesProvider(p.provider)
    if native == nil {
        return nil, errors.New("current role candidate has no native Anthropic provider")
    }
    events, err := native.StreamMessages(ctx, req)
    if err == nil || ctx.Err() != nil || p.failed {
        return events, err
    }
    p.server.recordRoleOutcome(p.current, false)
    if nextErr := p.advanceMessages(ctx, req); nextErr != nil {
        return nil, errors.Join(errRoleCandidatesExhausted, err, nextErr)
    }
    native = resolveMessagesProvider(p.provider)
    if native == nil {
        return nil, errors.New("fallback role candidate has no native Anthropic provider")
    }
    return native.StreamMessages(ctx, req)
}

func (p *roleFailoverProvider) advance(ctx context.Context, req *adapter.ChatRequest) error {
    next, err := p.server.resolveRoleAfter(ctx, p.alias, p.current.Qualified())
    if err != nil {
        return err
    }
    provider, ok := p.server.pool.Get(next.Backend)
    if !ok {
        return fmt.Errorf("%w: %s", errRoleCandidatesExhausted, next.Qualified())
    }
    p.failed = true
    p.current = next
    p.provider = provider
    if req != nil {
        req.Model = next.Bare
        req.RouteHealthModel = next.Bare
    }
    p.decision.Reason = "role_fallback"
    if req != nil && isJSONSchemaRequest(req.ResponseFormat) {
        normalized, schemaText, normalizeErr := normalizeStructuredRequest(req.ResponseFormat, capabilityForModel(p.server.snapshot().Config, next), req.Messages)
        if normalizeErr != nil {
            return fmt.Errorf("role fallback structured capability rejected: %w", normalizeErr)
        }
        req.ResponseFormat = normalized
        req.Messages = appendStructuredInstruction(req.Messages, []byte(schemaText), false)
    }
    if p.server.pool.IsLocalProvider(next.Backend) {
        p.decision.Backend = router.LocalBackend
        p.decision.CloudTarget = ""
    } else {
        p.decision.Backend = router.CloudBackend
        p.decision.CloudTarget = next.Backend
    }
    p.writer.Header().Set("X-Gateway-Model", next.Qualified())
    if entry := middleware.GetRequestLog(ctx); entry != nil {
        entry.FinalModel = next.Qualified()
        entry.FallbackUsed = true
        entry.Model = next.Bare
        entry.ModelMapped = next.Qualified()
        entry.ChannelName = provider.Name()
        entry.ChannelType = string(p.decision.Backend)
    }
    slog.Warn("role runtime fallback selected", "role", p.alias, "final_model", next.Qualified())
    return nil
}

func (s *Server) recordRoleOutcome(model config.ResolvedModel, success bool) {
    if s.cloudStrategy != nil {
        s.cloudStrategy.RecordRouteOutcome(model.Backend, model.Bare, success)
    }
}
