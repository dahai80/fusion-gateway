package adapter

import (
    "bytes"
    "context"
    "encoding/json"
    "log/slog"
    "net/http"
    "strconv"

    "go.opentelemetry.io/otel"
    "go.opentelemetry.io/otel/propagation"
    "go.opentelemetry.io/otel/trace"
)

type fusionHeadersKey struct{}

// canarySelectionKey (#834): gateway-set only — the canary adapter resolved
// by the routing engine for this request (chat_handlers.go) so every outbound
// upstream call carries X-Fusion-Adapter-Id + X-Fusion-Canary-Group and
// fusion-eval verdicts can attribute results per adapter/variant. Never read
// from client headers.
type canarySelectionKey struct{}

// WithCanarySelection stamps the canary routing outcome onto the context.
// adapter is the LoRA adapter id being hot-mounted; group is the routing
// variant ("sticky" | "sampled"). An empty adapter stores nothing —
// non-canary requests must not carry the headers.
func WithCanarySelection(ctx context.Context, adapter, group string) context.Context {
    if adapter == "" && group == "" {
        return ctx
    }
    return context.WithValue(ctx, canarySelectionKey{}, canarySelection{Adapter: adapter, Group: group})
}

func CanarySelectionFromContext(ctx context.Context) (adapter, group string) {
    selection, _ := ctx.Value(canarySelectionKey{}).(canarySelection)
    return selection.Adapter, selection.Group
}

type canarySelection struct {
    Adapter string
    Group   string
}

var fusionPassthroughHeaders = []string{
    "X-Fusion-Project-Id",
    "X-Fusion-Chat-Id",
    "X-Fusion-Route",
    "X-Space-Id",
    // R12 (audit): forward the request id so fusion-mlx/cloud logs correlate
    // back to the gateway request. The RequestID middleware stamps a generated
    // id onto r.Header when the client omits it, so this reads a value in both
    // the client-supplied and gateway-generated cases.
    "X-Request-ID",
    // #325: cross-service business trace id. Accepted from the client (ULID
    // issued by the business app), seeded by InitRequestLog when absent, and
    // forwarded to every upstream so gateway/rag/speech calls correlate under
    // one trace. Echoed back to the client in withMiddleware.
    "X-Fusion-Trace",
    // #654 (W6 OTel spine, cowork#464): fusion-cowork stamps every LLM call
    // with a W3C traceparent (run-execution trace) plus its own
    // x-fusion-trace-id. Forward both verbatim so one trace spans
    // workflow span → gateway → MLX inference. Verbatim is the fallback path:
    // when the observability middleware started a recording span,
    // InjectFusionHeaders re-writes traceparent below with the gateway span id
    // (same trace-id, fresh span) — the client's original traceparent only
    // survives when OTel tracing is off, which is exactly the zero-config
    // case cowork relies on.
    "X-Fusion-Trace-Id",
    "Traceparent",
}

func WithFusionHeaders(ctx context.Context, r *http.Request) context.Context {
    headers := make(map[string]string)
    for _, h := range fusionPassthroughHeaders {
        if v := r.Header.Get(h); v != "" {
            headers[h] = v
        }
    }
    if len(headers) == 0 {
        return ctx
    }
    return context.WithValue(ctx, fusionHeadersKey{}, headers)
}

func StripTenantHeaders(header http.Header) {
    for _, name := range []string{"X-Tenant-Id", "X-Fusion-Tenant-ID", "X-Fusion-Tenant"} {
        header.Del(name)
    }
}

func InjectFusionHeaders(ctx context.Context, req *http.Request) {
    StripTenantHeaders(req.Header)
    headers, _ := ctx.Value(fusionHeadersKey{}).(map[string]string)
    for k, v := range headers {
        req.Header.Set(k, v)
    }
    // #150 Gap1/#860: tenant identity comes only from authenticated request
    // context. Client-supplied tenant headers were removed above; all three
    // spellings carry the same verified value for downstream compatibility.
    // Unknown identity (anonymous, master, or legacy key) leaves them absent.
    tenant := TenantFromContext(ctx)
    if tenant != "" {
        req.Header.Set("X-Tenant-Id", tenant)
        req.Header.Set("X-Fusion-Tenant-ID", tenant)
        req.Header.Set("X-Fusion-Tenant", tenant)
    }
    target := ""
    path := ""
    if req.URL != nil {
        target = req.URL.Host
        path = req.URL.Path
        if target == "" {
            target = req.URL.Opaque
        }
    }
    slog.Info("authenticated downstream call",
        "tenant_id", tenant,
        "trace_id", req.Header.Get("X-Fusion-Trace"),
        "target", target,
        "path", path,
        "method", req.Method)
    // #262 K2: propagate the gateway-authenticated caller identity downstream
    // as X-Fusion-Principal (the resolved API-key name) so upstream modules
    // can attribute requests without re-authenticating them. Gateway-set
    // only, never client passthrough. Empty (anonymous/admin-JWT paths)
    // omits the header.
    if principal, _ := ctx.Value(principalCtxKey{}).(string); principal != "" {
        req.Header.Set("X-Fusion-Principal", principal)
    }
    // #834: canary attribution headers — X-Fusion-Adapter-Id names the LoRA
    // adapter hot-mounted for this request, X-Fusion-Canary-Group the routing
    // variant that selected it ("sticky" | "sampled"). Set only by the
    // gateway from the routing decision (WithCanarySelection), so eval
    // verdicts aggregate per adapter/variant without trusting client input.
    if sel, _ := ctx.Value(canarySelectionKey{}).(canarySelection); sel.Adapter != "" {
        req.Header.Set("X-Fusion-Adapter-Id", sel.Adapter)
        if sel.Group != "" {
            req.Header.Set("X-Fusion-Canary-Group", sel.Group)
        }
    }
    // #157 items 2+3: forward identity lease scheduling signals so fusion-mlx
    // can apply VRAM priority + KV cache-tag isolation on its side. The
    // gateway is non-invasive (no allocator/cache here); these headers are the
    // signal contract. X-Fusion-Priority: 1=low, 2=normal, 3=high (P0
    // preempts, P2 idle-queues). X-Fusion-Max-Tokens caps the generation so a
    // low-priority batch cannot monopolize KV cache. Omitted when identity is
    // disabled (single-tenant default preserves back-compat).
    if sig := LeaseSignalsFromContext(ctx); sig.Priority > 0 {
        req.Header.Set("X-Fusion-Priority", strconv.Itoa(int(sig.Priority)))
        if sig.MaxAllowedTokens > 0 {
            req.Header.Set("X-Fusion-Max-Tokens", strconv.Itoa(int(sig.MaxAllowedTokens)))
        }
        slog.Debug("injected identity lease signals onto upstream",
            "priority", sig.Priority, "max_tokens", sig.MaxAllowedTokens, "path", req.URL.Path)
    }
    // #129 Gap 2: propagate the OTel trace context (traceparent + baggage) onto
    // the outbound upstream request so the distributed trace chain survives the
    // gateway→fusion-mlx / gateway→cloud hop. The handler ctx carries the span
    // started by observability.HTTPMiddleware; Inject writes W3C headers from
    // it. No-op when OTel is disabled (no tracer → no span → Inject is empty).
    if span := trace.SpanFromContext(ctx); span.IsRecording() {
        otel.GetTextMapPropagator().Inject(ctx, propagation.HeaderCarrier(req.Header))
        slog.Debug("injected otel traceparent onto upstream request",
            "trace_id", span.SpanContext().TraceID().String(),
            "span_id", span.SpanContext().SpanID().String())
    }
}

// tenantCtxKey carries the gateway-derived tenant id through the request ctx.
// Set by middleware (auth/rbac) via WithTenant after resolving the credential's
// key->team binding; read by InjectFusionHeaders to stamp X-Fusion-Tenant.
type tenantCtxKey struct{}

// WithTenant attaches the gateway-authoritative tenant id to ctx so every
// outbound adapter forward carries X-Fusion-Tenant. Callers pass the tenant
// resolved from the credential (Store.GetTeamByKey), never a client-supplied
// value. Empty tenantID is a no-op (returns ctx unchanged).
func WithTenant(ctx context.Context, tenantID string) context.Context {
    if tenantID == "" {
        return ctx
    }
    return context.WithValue(ctx, tenantCtxKey{}, tenantID)
}

// principalCtxKey carries the resolved API-key name through the request ctx.
// Set by the auth middleware after key resolution; read by InjectFusionHeaders
// to stamp X-Fusion-Principal (#262 K2).
type principalCtxKey struct{}

// WithPrincipal attaches the gateway-authenticated caller identity (API-key
// name) to ctx so outbound adapter forwards carry X-Fusion-Principal. Empty
// name is a no-op.
func WithPrincipal(ctx context.Context, name string) context.Context {
    if name == "" {
        return ctx
    }
    return context.WithValue(ctx, principalCtxKey{}, name)
}

// TenantFromContext returns the gateway-derived tenant id, or "".
func TenantFromContext(ctx context.Context) string {
    tenant, _ := ctx.Value(tenantCtxKey{}).(string)
    return tenant
}

// leaseSignalsKey carries the identity-lease scheduling signals (#157 items
// 2+3) through ctx so InjectFusionHeaders can stamp them onto the outbound
// upstream request. Set by middleware.IdentityAuth from the
// AuthorizeAndAcquire response (tenant_context.priority + max_allowed_tokens).
// The gateway is non-invasive: it does not run a VRAM allocator or KV cache
// (those live in fusion-mlx). It forwards these signals as headers so
// fusion-mlx can apply VRAM priority (P0 preempts, P2 idle-queues) and KV
// cache-tag isolation (tenant:{tenant_id}: prefix) on its side when it
// implements them. Empty/zero values are omitted (single-tenant default).
type leaseSignalsKey struct{}

// LeaseSignals holds the per-request scheduling signals from identity.
type LeaseSignals struct {
    Priority        int32 // 0=unspecified, 1=low(P2), 2=normal(P1), 3=high(P0)
    MaxAllowedTokens int32
}

// WithLeaseSignals attaches identity lease scheduling signals to ctx.
func WithLeaseSignals(ctx context.Context, s LeaseSignals) context.Context {
    if s.Priority == 0 && s.MaxAllowedTokens == 0 {
        return ctx
    }
    return context.WithValue(ctx, leaseSignalsKey{}, s)
}

// LeaseSignalsFromContext returns the identity lease signals, or zero value.
func LeaseSignalsFromContext(ctx context.Context) LeaseSignals {
    s, _ := ctx.Value(leaseSignalsKey{}).(LeaseSignals)
    return s
}

// FusionHeadersFromContext returns the passthrough header map carried in ctx
// (set by WithFusionHeaders), or nil. Used to copy fusion headers onto a
// decoupled ctx (e.g. the resumable-stream pump's liveCtx, issue #116) so
// outbound upstream requests still propagate X-Request-ID / auth headers.
func FusionHeadersFromContext(ctx context.Context) map[string]string {
    headers, _ := ctx.Value(fusionHeadersKey{}).(map[string]string)
    return headers
}

// WithFusionHeadersMap attaches a pre-built header map to ctx (the inverse of
// FusionHeadersFromContext), so a decoupled ctx inherits the inbound headers
// without an *http.Request.
func WithFusionHeadersMap(ctx context.Context, headers map[string]string) context.Context {
    if len(headers) == 0 {
        return ctx
    }
    cp := make(map[string]string, len(headers))
    for k, v := range headers {
        cp[k] = v
    }
    return context.WithValue(ctx, fusionHeadersKey{}, cp)
}

func SpaceIDFromContext(ctx context.Context) string {
    headers, _ := ctx.Value(fusionHeadersKey{}).(map[string]string)
    if headers == nil {
        return ""
    }
    return headers["X-Space-Id"]
}

type ChatMessage struct {
    Role    string      `json:"role"`
    Content interface{} `json:"content"`
    // ToolCalls carries OpenAI assistant tool_calls (function name/arguments)
    // reconstructed from Anthropic tool_use blocks (#319). Only the
    // Anthropic→OpenAI request conversion populates it; OpenAI-native
    // requests already inline tool_calls in their own message payloads.
    ToolCalls interface{} `json:"tool_calls,omitempty"`
    // ToolCallID pairs with Role "tool" messages (OpenAI shape) rebuilt from
    // Anthropic tool_result blocks (#319).
    ToolCallID string `json:"tool_call_id,omitempty"`
}

type ChatRequest struct {
    // #995: never serialize local eviction metadata into generic provider bodies.
    LocalKVBranch *KVBranchHint `json:"-"`
    LocalPin      string        `json:"-"` // Resolved backend key, never a client-supplied URL.
    Model         string         `json:"model"`
    // RouteHealthModel retains the resolved bare model when the upstream ID is mapped.
    RouteHealthModel string      `json:"-"`
    Messages      []ChatMessage  `json:"messages"`
    Temperature   *float64       `json:"temperature,omitempty"`
    MaxTokens     *int           `json:"max_tokens,omitempty"`
    Stream        bool           `json:"stream"`
    StreamOptions *StreamOptions `json:"stream_options,omitempty"`
    Stop          []string       `json:"stop,omitempty"`
    TopP          *float64       `json:"top_p,omitempty"`
    // N passes the OpenAI `n` (multi-choice sampling count) through to
    // backends that support it (fusion-mlx fan-out, OpenAI-compatible cloud).
    // Issue #931: without this field the gateway rebuilt the upstream body
    // from the struct and silently dropped n, so GRPO trainers and other
    // n>1 callers received 1 choice instead of N. Nil = omit (legacy shape).
    N             *int           `json:"n,omitempty"`
    Tools         interface{}    `json:"tools,omitempty"`
    ToolChoice    interface{}    `json:"tool_choice,omitempty"`
    // Adapters passes one or more LoRA adapter names to fusion-mlx so it
    // hot-mounts the derived engine (e.g. "lora-code") on top of the pre-loaded
    // base model. Opaque to cloud providers; only fusion-mlx consumes it. May
    // be a string or []string — fusion-mlx accepts both shapes.
    Adapters      interface{}    `json:"adapters,omitempty"`
    // ResponseFormat passes OpenAI constrained-decoding params (json_schema /
    // json_object) through to fusion-mlx (xgrammar/llguidance backend). The
    // The gateway validates json_schema responses and downgrades native
    // constraints when the selected model has no verified native capability.
    ResponseFormat interface{}   `json:"response_format,omitempty"`
    // Grammar passes a GBNF grammar string or alias (e.g. "bnup-socratic")
    // to fusion-mlx for constrained generation. The gateway does not compile
    // it — fusion-mlx resolves aliases and compiles via xgraph/llguidance.
    // Opaque to cloud providers; only fusion-mlx consumes it. Issue #184.
    Grammar string `json:"grammar,omitempty"`
    // GrammarBackend optionally selects the constraint backend: "auto"
    // (default), "llguidance", or "xgraph". Forwarded to fusion-mlx only.
    GrammarBackend string `json:"grammar_backend,omitempty"`
}

type StreamOptions struct {
    IncludeUsage bool `json:"include_usage"`
}

type StreamChunk struct {
    ID        string         `json:"id"`
    Object    string         `json:"object"`
    Created   int64          `json:"created"`
    Model     string         `json:"model"`
    // ModelVersion (#324): effective model version behind the served
    // deployment, stamped per-chunk by providers that know it (azure-openai).
    ModelVersion string        `json:"model_version,omitempty"`
    Choices      []ChoiceDelta `json:"choices"`
    Usage        *UsageResponse `json:"usage,omitempty"`
    Error        json.RawMessage `json:"error,omitempty"`
    Degraded     bool           `json:"degraded,omitempty"`
    // UsageUnreliable is set on the upstream [DONE] marker after a malformed frame.
    UsageUnreliable bool `json:"-"`
    // E1 (audit): Raw carries the verbatim upstream SSE data bytes for
    // OpenAI-wire-format providers (fusion-mlx, openai_compatible). When set,
    // the server forward loop emits Raw directly instead of re-marshaling the
    // struct — skipping the json.Marshal the audit found burning 1-2 cores of
    // pure (de)serialization at ~50 concurrent long streams. The struct fields
    // above are still populated (parseSSEStream unmarshals into the struct for
    // usage/ID/model tracking AND sets Raw), so observability + token counting
    // are unchanged. omitempty keeps a freshly-built chunk (no Raw, e.g. the
    // synthetic usage chunk) marshaling exactly as before. Anthropic-format
    // providers build converted chunks (Anthropic→OpenAI) so they leave Raw
    // nil and the marshal path is unchanged — passthrough is only for paths
    // where the wire format is already OpenAI chunks.
    Raw json.RawMessage `json:"-"`
}

type ChoiceDelta struct {
    Index        int         `json:"index"`
    Delta        interface{} `json:"delta"`
    FinishReason *string     `json:"finish_reason,omitempty"`
}

type ChatResponse struct {
    ID      string         `json:"id"`
    Object  string         `json:"object"`
    Created int64          `json:"created"`
    Model   string         `json:"model"`
    // ModelVersion (#324): the effective model version behind the served
    // deployment (Azure OpenAI reports the underlying model here; other
    // providers leave it empty). Downstream audit records
    // (trace_id, prompt_version, model_version) rely on it.
    ModelVersion string       `json:"model_version,omitempty"`
    Choices      []ChatChoice `json:"choices"`
    Usage        UsageResponse `json:"usage"`
}

type ChatChoice struct {
    Index        int         `json:"index"`
    Message      interface{} `json:"message"`
    FinishReason string      `json:"finish_reason"`
}

type UsageResponse struct {
    PromptTokens     int `json:"prompt_tokens"`
    CompletionTokens int `json:"completion_tokens"`
    TotalTokens      int `json:"total_tokens"`
    // PromptTokensDetails captures OpenAI-style usage.prompt_tokens_details,
    // most importantly cached_tokens — upstream KV/prompt cache hits (#421).
    PromptTokensDetails *PromptTokensDetails `json:"prompt_tokens_details,omitempty"`
}

type PromptTokensDetails struct {
    CachedTokens int `json:"cached_tokens"`
}

// CachedTokenCount returns upstream prompt-cache hit tokens across both
// wire conventions: OpenAI prompt_tokens_details.cached_tokens and (via the
// Anthropic adapter mapping) cache_read_input_tokens.
func (u *UsageResponse) CachedTokenCount() int {
    if u == nil || u.PromptTokensDetails == nil {
        return 0
    }
    return u.PromptTokensDetails.CachedTokens
}

type EmbeddingRequest struct {
    Model string   `json:"model"`
    Input []string `json:"input"`
}

func (r *EmbeddingRequest) UnmarshalJSON(data []byte) error {
    type alias EmbeddingRequest
    var raw struct {
        alias
        Input json.RawMessage `json:"input"`
    }
    if err := json.Unmarshal(data, &raw); err != nil {
        return err
    }
    r.Model = raw.alias.Model
    if len(raw.Input) == 0 {
        return nil
    }
    trimmed := bytes.TrimSpace(raw.Input)
    if len(trimmed) > 0 && trimmed[0] == '"' {
        var s string
        if err := json.Unmarshal(trimmed, &s); err != nil {
            return err
        }
        r.Input = []string{s}
        return nil
    }
    var inputs []string
    if err := json.Unmarshal(trimmed, &inputs); err != nil {
        return err
    }
    r.Input = inputs
    return nil
}

type EmbeddingResponse struct {
    Object string            `json:"object"`
    Data   []EmbeddingData   `json:"data"`
    Model  string            `json:"model"`
    Usage  UsageResponse     `json:"usage"`
}

type EmbeddingData struct {
    Object    string    `json:"object"`
    Embedding []float64 `json:"embedding"`
    Index     int       `json:"index"`
}

type RerankRequest struct {
    Model           string   `json:"model"`
    Query           string   `json:"query"`
    Documents       []string `json:"documents"`
    TopN            *int     `json:"top_n,omitempty"`
    ReturnDocuments bool     `json:"return_documents,omitempty"`
}

type RerankResponse struct {
    ID      string         `json:"id"`
    Model   string         `json:"model"`
    Results []RerankResult `json:"results"`
    Usage   UsageResponse  `json:"usage"`
}

type RerankResult struct {
    Index          int             `json:"index"`
    RelevanceScore float64         `json:"relevance_score"`
    // #671: fusion-mlx emits `document` as null (return_documents=false) or
    // an object {"text": ...} (true) — never the bare string the old *string
    // shape assumed, so every decode of a real rerank response failed. No
    // gateway consumer reads the field: keep it verbatim passthrough.
    Document json.RawMessage `json:"document,omitempty"`
}

type ModelInfo struct {
    ID                string   `json:"id"`
    Object            string   `json:"object"`
    OwnedBy           string   `json:"owned_by"`
    AvailableBackends []string `json:"available_backends,omitempty"`
    // Loaded reports whether the model is actually resident in a local engine
    // (fusion-mlx). false for cloud-only or registered-but-unloaded local
    // models so downstream consumers can distinguish "listed" from "servable"
    // (#59). Omitted for cloud models where the concept does not apply.
    Loaded bool `json:"loaded,omitempty"`
    // Local marks a model served by a local backend (fusion-mlx/kb/hub or a
    // loopback endpoint) so offline-boundary consumers can filter the merged
    // catalog without probing the engine (#940). Omitted for cloud entries.
    Local bool `json:"local,omitempty"`
    // Modality is the engine-level model kind surfaced by fusion-mlx
    // /v1/models ("text" | "image" | "video" | "audio" | "draft") so
    // downstream chat-model filters can exclude non-chat entries (#245).
    // Empty for cloud catalogs that do not declare one.
    Modality string `json:"modality,omitempty"`
    // Capabilities mirrors fusion-mlx per-model capability flags; nil when
    // the backend does not declare them.
    Capabilities *ModelCapabilities `json:"capabilities,omitempty"`
    // Languages mirrors fusion-mlx per-model language capability metadata
    // (#330, fusion-mlx#1416): lowercase ISO codes the model advertises
    // (e.g. ["ar","en"]). Empty = unknown/undeclared — never guessed.
    Languages []string `json:"languages,omitempty"`
    // EngineType is the normalized cross-project alias derived from
    // Modality+Capabilities (adapter.NormalizedEngineType) honoring the
    // fusion-cowork chat-model filter contract (#245). Omitted when no
    // engine metadata is declared.
    EngineType string `json:"engine_type,omitempty"`
    // Backend names the gateway backend (config backends: key) that listed
    // this model, so a model served by several providers is explicitly
    // attributable (plan §13.2). Omitted when unknown.
    Backend string `json:"fusion_backend,omitempty"`
    // QualifiedID is the deterministic request form "backend/id" that pins
    // a request to this provider (plan §13.2). Same shape the client sends
    // in the model field to bypass the routing chain.
    QualifiedID string `json:"fusion_qualified_id,omitempty"`
}

type ModelCapabilities struct {
    TextGeneration   bool `json:"text_generation"`
    ToolCalling      bool `json:"tool_calling"`
    StructuredOutput bool `json:"structured_output"`
    Vision           bool `json:"vision"`
    Embedding        bool `json:"embedding"`
}

// NormalizedEngineType derives the cross-project `engine_type` alias from the
// engine-declared metadata (#245). fusion-cowork's chat-model filter keys on
// engine_type with a non-chat set {image_gen, video_gen, image, video, tts,
// stt, audio, embedding, rerank}; emitting the raw modality would leave
// embedding models (bge-m3: modality=text, capabilities.embedding=true)
// misclassified as chat. Priority: embedding capability > non-text modality
// > text. "" means "no engine metadata declared" (most cloud catalogs) and is
// omitted from the wire — consumers then default to chat, which is correct
// for cloud catalogs. Note "draft" (speculative-decoding draft models) is NOT
// in cowork's non-chat set — tracked upstream on the cowork side.
func NormalizedEngineType(m ModelInfo) string {
    if m.Capabilities != nil && m.Capabilities.Embedding {
        return "embedding"
    }
    return m.Modality
}

type ImageRequest struct {
    Model  string `json:"model"`
    Prompt string `json:"prompt"`
    N      int    `json:"n,omitempty"`
    Size   string `json:"size,omitempty"`
}

type ImageResponse struct {
    Created int64       `json:"created"`
    Data    []ImageData `json:"data"`
}

type ImageData struct {
    URL           string `json:"url,omitempty"`
    B64JSON       string `json:"b64_json,omitempty"`
    RevisedPrompt string `json:"revised_prompt,omitempty"`
}

type Provider interface {
    Name() string
    HealthCheck(ctx context.Context) error
    Chat(ctx context.Context, req *ChatRequest) (*ChatResponse, error)
    StreamChat(ctx context.Context, req *ChatRequest) (<-chan StreamChunk, error)
    Embedding(ctx context.Context, req *EmbeddingRequest) (*EmbeddingResponse, error)
    Rerank(ctx context.Context, req *RerankRequest) (*RerankResponse, error)
    ListModels(ctx context.Context) ([]ModelInfo, error)
}
