package adapter

import (
    "bytes"
    "context"
    "encoding/json"
    "errors"
    "fmt"
    "log/slog"
    "net/http"
    "net/http/httputil"
    "net/url"
    "sort"
    "strings"
    "sync"
    "sync/atomic"
    "time"
    "unicode/utf8"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/httpx"
    "github.com/fusion-gateway/fusion-gateway/internal/safego"
)

// ErrLocalSlotFull is returned by every fusion-mlx inference method
// (Chat/StreamChat/Embedding/Rerank) when the local concurrency hard cap
// (max_concurrent) is reached. It is the single source of truth for the
// RR4 hard slot cap: the counter check and increment happen as one atomic
// CAS in tryInFlightAcquire, closing the TOCTOU window the engine's P5
// advisory read-only check left open. Handlers catch this sentinel and
// divert the request to cloud instead of overflowing fusion-mlx's UMA/KV
// cache. A nil/zero max means no cap (legacy behavior), so this error is
// never returned in that mode.
var ErrLocalSlotFull = errors.New("local inference slot full: max_concurrent reached, divert to cloud")

type FusionMLXProvider struct {
    baseURL          string
    apiKey           string
    httpClient       *http.Client
    streamHTTPClient *http.Client
    inFlightCounter  atomic.Int64
    maxConcurrent    int64
    lastGCTime       atomic.Int64
    cfg              config.GCConfig
    routeHeader      string
    routeHeaderValue string
    modelSet         atomic.Value
    modelInfos       atomic.Value
    gcPending        atomic.Bool
    reverseProxy     *httputil.ReverseProxy
    reverseProxyOnce atomic.Bool

    // #1008: auth-failure backoff state. A 401/403 from the engine during
    // model refresh is config drift (key mismatch), not a transient fault —
    // the refresh loop retries every 5s, which buried one drift under ~5k
    // identical WARN lines a day. While the backoff window is open the
    // provider short-circuits refresh attempts (no upstream call) and logs
    // ONE distinct ERROR per escalation instead of a WARN per attempt.
    authMu         sync.Mutex
    authFails      int
    authRetryAfter time.Time
}

// authBackoffBase is the initial backoff after the first auth failure; it
// doubles per consecutive failure up to authBackoffMax. Package vars so
// tests can shrink the windows.
var (
    authBackoffBase = 5 * time.Second
    authBackoffMax  = 5 * time.Minute
)

// isAuthStatusError reports whether the error is an HTTP 401/403 from the
// upstream (key mismatch / insufficient scope) rather than a transport or
// server fault. Error strings are produced by the ListModels/Chat paths as
// "list models returned status %d: %s".
func isAuthStatusError(err error) bool {
    if err == nil {
        return false
    }
    s := err.Error()
    return strings.Contains(s, "status 401") || strings.Contains(s, "status 403")
}

// authBackoffAllowed reports whether a refresh attempt may reach upstream
// right now (backoff window closed or never armed).
func (p *FusionMLXProvider) authBackoffAllowed() bool {
    p.authMu.Lock()
    defer p.authMu.Unlock()
    return !time.Now().Before(p.authRetryAfter)
}

// recordAuthFailure escalates the backoff and emits the single distinct
// ERROR for this window. Subsequent failures inside the window are silent.
func (p *FusionMLXProvider) recordAuthFailure(err error) {
    p.authMu.Lock()
    p.authFails++
    fails := p.authFails
    backoff := authBackoffBase << (fails - 1)
    if backoff > authBackoffMax || backoff <= 0 {
        backoff = authBackoffMax
    }
    p.authRetryAfter = time.Now().Add(backoff)
    p.authMu.Unlock()
    // One loud, greppable line per escalation — the operator signal that the
    // backend api_key no longer matches the engine (issue #1008).
    slog.Error("backend auth rejected on model refresh (401/403) — backend api_key does not match the engine key",
        "backend", "fusion-mlx",
        "consecutive_failures", fails,
        "retry_in", backoff.String(),
        "error", err)
}

// clearAuthFailure resets the backoff state after a successful refresh.
func (p *FusionMLXProvider) clearAuthFailure() {
    p.authMu.Lock()
    p.authFails = 0
    p.authRetryAfter = time.Time{}
    p.authMu.Unlock()
}

func NewFusionMLXProvider(backendCfg config.BackendConfig, routingCfg config.RoutingConfig) *FusionMLXProvider {
    timeout := backendCfg.Timeout
    if timeout == 0 {
        timeout = 120 * time.Second
    }

    // Trim a trailing slash so baseURL+"/v1/..." never produces a double slash.
    // The UDS convention uses the dummy host http://unix/ (trailing slash), and
    // every direct path join (Chat/StreamChat/ListModels/HealthCheck/...) would
    // otherwise build http://unix//v1/chat/completions, which uvicorn 404s.
    // ReverseProxy is unaffected (it url.Parses baseURL and only reads
    // scheme/host, leaving the request path intact).
    base := strings.TrimRight(backendCfg.BaseURL, "/")
    // RR4: pin the local concurrency hard cap on the provider so every
    // inference path enforces it atomically at Acquire time. The engine's
    // P5 check is advisory (reads under RLock, increments later) and left a
    // TOCTOU window; this is the authoritative gate. <=0 = no cap (legacy).
    maxConcurrent := int64(routingCfg.LocalPriority.MaxConcurrent)
    if maxConcurrent < 0 {
        maxConcurrent = 0
    }
    // R3 (audit): streamHTTPClient has no overall Timeout so local long
    // generation (large max_tokens, reasoning models) is not truncated at 120s
    // and the 180s idle watchdog becomes real protection. Clone the capped
    // transport, keep ResponseHeaderTimeout for fast TTFB-fail. Mirrors
    // anthropic.go / openai_compatible.go dual-client. Non-stream keeps bounded.
    baseTransport := TransportForBackend(backendCfg)
    streamTransport, ok := baseTransport.(*http.Transport)
    if !ok {
        slog.Warn("TransportForBackend not *http.Transport, stream client cannot set ResponseHeaderTimeout", "backend", backendCfg.BaseURL)
        streamTransport = &http.Transport{ResponseHeaderTimeout: httpx.ResolveResponseHeaderTimeout(backendCfg), Proxy: http.ProxyFromEnvironment}
    } else {
        streamTransport = streamTransport.Clone()
        streamTransport.ResponseHeaderTimeout = httpx.ResolveResponseHeaderTimeout(backendCfg)
    }

    return &FusionMLXProvider{
        baseURL:          base,
        apiKey:           backendCfg.APIKey,
        httpClient:       &http.Client{Timeout: timeout, Transport: baseTransport},
        streamHTTPClient: &http.Client{Timeout: 0, Transport: streamTransport},
        maxConcurrent:    maxConcurrent,
        cfg:              backendCfg.GC,
        routeHeader:      routingCfg.Negotiation.RouteHeader,
        routeHeaderValue: routingCfg.Negotiation.RouteHeaderValue,
    }
}

func (p *FusionMLXProvider) Name() string {
    return "fusion-mlx"
}

func (p *FusionMLXProvider) InFlight() int64 {
    return p.inFlightCounter.Load()
}

// MaxConcurrent returns the local hard concurrency cap (RR4). 0 = uncapped.
func (p *FusionMLXProvider) MaxConcurrent() int64 {
    return p.maxConcurrent
}

// tryInFlightAcquire is the RR4 hard slot cap: the check (Load >= max) and
// the increment (Add(1)) happen atomically against the same counter, closing
// the TOCTOU window the engine's P5 advisory read-only check left open (N
// concurrent Decide calls each observed inFlight < max, all routed local,
// overshooting by N-1). Returns (release, true) on success or (nil, false)
// when the cap is reached — callers then return ErrLocalSlotFull so the
// handler diverts to cloud. max <= 0 means no cap (legacy behavior): always
// succeeds, mirroring the old inFlightAcquire. The CAS loop guards against
// a race where two goroutines pass the Load check simultaneously: each Add
// re-reads, and if the post-increment value exceeds max the acquirer backs
// out (Add(-1)) and retries, bounding overshoot to zero.
func (p *FusionMLXProvider) tryInFlightAcquire() (func(), bool) {
    if p.maxConcurrent <= 0 {
        p.inFlightCounter.Add(1)
        return func() { p.inFlightCounter.Add(-1) }, true
    }
    for {
        cur := p.inFlightCounter.Load()
        if cur >= p.maxConcurrent {
            return nil, false
        }
        // Increment-then-recheck: atomic Add returns the new value, so if
        // another goroutine incremented between our Load and Add, we detect
        // the overshoot and back out. This is a single counter, so the
        // Load+Add pair is race-free against itself.
        after := p.inFlightCounter.Add(1)
        if after > p.maxConcurrent {
            p.inFlightCounter.Add(-1)
            // Retry: a slot may free up, or confirm full on next Load.
            continue
        }
        return func() { p.inFlightCounter.Add(-1) }, true
    }
}

func (p *FusionMLXProvider) ModelSet() map[string]bool {
    v := p.modelSet.Load()
    if v == nil {
        return nil
    }
    return v.(map[string]bool)
}

// ModelInfos returns the last-refreshed per-model metadata keyed by id
// (#330): carries fusion-mlx /v1/models fields including the Languages
// capability array. nil before the first successful refresh.
func (p *FusionMLXProvider) ModelInfos() map[string]ModelInfo {
    v := p.modelInfos.Load()
    if v == nil {
        return nil
    }
    return v.(map[string]ModelInfo)
}

// CachedModelInfos (#940) flattens the last-refreshed model metadata into a
// slice for catalog consumers: when the live listing fails (engine restart
// rotated its API key, listing answers 401), the /v1/models endpoint serves
// this last-known set instead of silently dropping every engine-local id.
// Empty before the first successful refresh.
func (p *FusionMLXProvider) CachedModelInfos() []ModelInfo {
    infos := p.ModelInfos()
    if len(infos) == 0 {
        return nil
    }
    out := make([]ModelInfo, 0, len(infos))
    for _, m := range infos {
        out = append(out, m)
    }
    return out
}

// AcquireLocalSlot exposes the RR4 slot accounting to the local-slot
// decorator (WrapLocalSlot) so a local-classified serving provider — e.g. an
// openai-compatible backend pointed at this same fusion-mlx engine (#210) —
// enforces the same max_concurrent cap and increments the same in-flight
// counter the router reads. The serving provider holds the slot; this role
// instance is the counter authority.
func (p *FusionMLXProvider) AcquireLocalSlot() (func(), bool) {
    return p.tryInFlightAcquire()
}

// RefreshModelSet re-fetches the fusion-mlx model list + loaded overlay into
// the atomic modelSet/modelInfos slots. Returns true when the refresh
// succeeded, false when ListModels failed (state kept from the last success).
// #343: callers use the return value to retry a cold-start refresh — a failed
// initial refresh left the router with a nil local model set for up to 60s,
// disabling the P0.2 local-exclusive hoist and P6 availability guard.
func (p *FusionMLXProvider) RefreshModelSet(ctx context.Context) bool {
    // #1008: short-circuit inside the auth backoff window — no upstream call,
    // no log line (the single ERROR was already emitted on escalation).
    if !p.authBackoffAllowed() {
        return false
    }
    models, err := p.ListModels(ctx)
    if err != nil {
        if isAuthStatusError(err) {
            p.recordAuthFailure(err)
        } else {
            slog.Warn("failed to refresh model set", "error", err)
        }
        return false
    }
    p.clearAuthFailure()
    // Loaded overlay (#59/#330): /v1/models lists registered models, not
    // residency — the authoritative loaded set is /health loaded_models,
    // same source the models endpoint uses. Stamped here so the stored
    // ModelInfos (language routing candidates) carry servable state.
    loadedSet := map[string]bool{}
    if detail := p.HealthDetail(ctx); detail.FetchError == nil {
        for _, id := range detail.LoadedModels {
            loadedSet[id] = true
        }
    } else {
        slog.Warn("model set refresh: health detail failed, loaded flags may be stale", "error", detail.FetchError)
    }
    m := make(map[string]bool, len(models))
    infos := make(map[string]ModelInfo, len(models))
    for _, model := range models {
        m[model.ID] = true
        if loadedSet[model.ID] {
            model.Loaded = true
        }
        infos[model.ID] = model
    }
    // #761: fusion-mlx's chat path serves bare alias ids that its listing
    // omits (e.g. it lists mlx-community--Qwen3-32B-4bit but accepts
    // Qwen3-32B-4bit). Register the terminal "--"-segment of every listing
    // id as an alias so the router's membership checks (P0.15 doomed-route
    // guard, P6 availability) stay consistent with what the backend actually
    // serves — otherwise a backend restart that changes the listing shape
    // hard-blocks clients using the previously-working alias. Sorted keys
    // keep first-wins deterministic on alias collisions; ModelInfos is left
    // keyed by listing ids only so routing candidates are not double-counted.
    aliases := registerListingAliases(m)
    p.modelSet.Store(m)
    p.modelInfos.Store(infos)
    slog.Info("refreshed local model set", "count", len(m), "loaded", len(loadedSet), "aliases", aliases)
    return true
}

// registerListingAliases (#761) adds the terminal segment after the last "--"
// of every listing id as an alias key when it is not already present.
// #1028: it also registers the slash-form twin ("/" for "--") — fusion-mlx
// serves HF-style slash ids natively, so the router's servable set must
// accept the spelling clients naturally use; the MLX adapter's
// canonicalizeModelID rewrites the slash form to the engine-canonical dash
// id before the upstream call. Returns the number of aliases added.
func registerListingAliases(m map[string]bool) int {
    keys := make([]string, 0, len(m))
    for k := range m {
        keys = append(keys, k)
    }
    sort.Strings(keys)
    added := 0
    for _, id := range keys {
        i := strings.LastIndex(id, "--")
        if i < 0 {
            continue
        }
        alias := id[i+2:]
        if alias != "" && !m[alias] {
            m[alias] = true
            added++
        }
        // #1028: slash-form twin, independent of the terminal alias above
        // (a terminal-alias collision must not suppress it). Skip
        // trailing-separator residue ("x--" would map to "x/") — same
        // reason the empty terminal segment is skipped.
        slash := strings.ReplaceAll(id, "--", "/")
        if !strings.HasSuffix(slash, "/") && !m[slash] {
            m[slash] = true
            added++
        }
    }
    return added
}

func (p *FusionMLXProvider) HealthCheck(ctx context.Context) error {
    req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.baseURL+"/health", nil)
    if err != nil {
        return fmt.Errorf("create health check request: %w", err)
    }

    resp, err := p.httpClient.Do(req)
    if err != nil {
        return fmt.Errorf("health check failed: %w", err)
    }
    defer resp.Body.Close()

    if resp.StatusCode != http.StatusOK {
        return fmt.Errorf("health check returned status %d", resp.StatusCode)
    }

    return nil
}

func (p *FusionMLXProvider) ReadyCheck(ctx context.Context) error {
    req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.baseURL+"/readyz", nil)
    if err != nil {
        return fmt.Errorf("create ready check request: %w", err)
    }

    resp, err := p.httpClient.Do(req)
    if err != nil {
        return fmt.Errorf("ready check failed: %w", err)
    }
    defer resp.Body.Close()

    if resp.StatusCode != http.StatusOK {
        return fmt.Errorf("ready check returned status %d", resp.StatusCode)
    }

    return nil
}

// MLXHealthDetail is the authoritative model-loaded state parsed from the
// fusion-mlx /health endpoint. fusion-mlx returns model_loaded/loaded_models
// here regardless of process liveness, so this is the signal downstream
// consumers (fusion-design check-mlx, fusion-studio) must rely on instead of
// a bare 200 (#59).
type MLXHealthDetail struct {
    ProcessAlive  bool
    ModelLoaded   bool
    LoadedModels  []string
    FetchError    error
}

// HealthDetail probes fusion-mlx /health and decodes the model_loaded/
// loaded_models fields. A non-200 or transport error sets ProcessAlive=false
// and returns the error in the struct (never a Go error return) so callers
// can render a structured health payload without a panic/recover dance.
func (p *FusionMLXProvider) HealthDetail(ctx context.Context) MLXHealthDetail {
    req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.baseURL+"/health", nil)
    if err != nil {
        slog.Warn("fusion-mlx health detail request build failed", "error", err)
        return MLXHealthDetail{FetchError: err}
    }
    InjectFusionHeaders(ctx, req)

    resp, err := p.httpClient.Do(req)
    if err != nil {
        slog.Warn("fusion-mlx health detail fetch failed", "error", err)
        return MLXHealthDetail{FetchError: err}
    }
    defer resp.Body.Close()

    detail := MLXHealthDetail{ProcessAlive: resp.StatusCode == http.StatusOK}
    if !detail.ProcessAlive {
        detail.FetchError = fmt.Errorf("fusion-mlx /health returned status %d", resp.StatusCode)
        slog.Warn("fusion-mlx process not healthy", "status", resp.StatusCode)
        return detail
    }

    var body struct {
        Status       string   `json:"status"`
        Ready        bool     `json:"ready"`
        ModelLoaded  bool     `json:"model_loaded"`
        LoadedModels []string `json:"loaded_models"`
    }
    if err := json.NewDecoder(LimitResponseReader(resp.Body)).Decode(&body); err != nil {
        slog.Warn("fusion-mlx health body decode failed", "error", err)
        detail.FetchError = err
        return detail
    }
    detail.ModelLoaded = body.ModelLoaded
    detail.LoadedModels = body.LoadedModels
    if detail.LoadedModels == nil {
        detail.LoadedModels = []string{}
    }
    slog.Debug("fusion-mlx health detail", "model_loaded", detail.ModelLoaded, "loaded_models", detail.LoadedModels)
    return detail
}

// canonicalizeModelID (#501): fusion-mlx keys its registry by the raw
// requested id while its scan-normalized ids replace "/" with "--". A
// request spelling the id with "/" therefore loads a second copy of weights
// already resident under the dash form — doubling engine memory and tripping
// the router's mlx_memory_overload local-routing check. When the
// dash-normalized form matches a model in the engine registry (last
// successful ListModels refresh), rewrite the request id to it; anything
// else (no slash, unknown id, no refreshed registry) passes through
// untouched so exotic ids are never mangled.
func (p *FusionMLXProvider) canonicalizeModelID(id string) string {
    infos := p.ModelInfos()
    if infos == nil {
        return id
    }
    if _, ok := infos[id]; ok {
        return id
    }
    if strings.Contains(id, "/") {
        normalized := strings.ReplaceAll(id, "/", "--")
        if _, ok := infos[normalized]; !ok {
            return id
        }
        slog.Info("model id normalized to engine-canonical form", "requested", id, "canonical", normalized)
        return normalized
    }
    // #761: a bare alias that misses the registry resolves to the single
    // listing id whose terminal "--"-segment matches it, so the engine keys
    // the request by its canonical id instead of registering a second copy
    // of already-resident weights (same double-load hazard as #501).
    matches := make([]string, 0, 2)
    for canonical := range infos {
        if strings.HasSuffix(canonical, "--"+id) {
            matches = append(matches, canonical)
        }
    }
    if len(matches) != 1 {
        // zero matches = unknown id passes through; multiple matches =
        // ambiguous alias, let the engine decide rather than guess.
        return id
    }
    slog.Info("model alias resolved to engine-canonical form", "requested", id, "canonical", matches[0])
    return matches[0]
}

// KVBranchHint mirrors the engine's strict schema. Reject malformed updates
// before routing so client errors cannot count against the local breaker.
type KVBranchHint struct {
    ID      string `json:"id"`
    Version int64  `json:"version"`
    End     bool   `json:"end,omitempty"`
}

func (h *KVBranchHint) UnmarshalJSON(data []byte) error {
    var fields map[string]json.RawMessage
    var id string
    var version *int64
    var end *bool
    invalid := errors.New("invalid kv_branch")
    if json.Unmarshal(data, &fields) != nil || json.Unmarshal(fields["id"], &id) != nil ||
        strings.TrimSpace(id) == "" || utf8.RuneCountInString(id) > 128 ||
        json.Unmarshal(fields["version"], &version) != nil || version == nil || *version < 0 {
        return invalid
    }
    if raw, ok := fields["end"]; ok {
        if json.Unmarshal(raw, &end) != nil || end == nil {
            return invalid
        }
        delete(fields, "end")
    }
    if len(fields) != 2 {
        return invalid
    }
    *h = KVBranchHint{ID: id, Version: *version, End: end != nil && *end}
    return nil
}

// FusionMLXChatRequest extends the native wire only.
type FusionMLXChatRequest struct {
    *ChatRequest
    KVBranch *KVBranchHint `json:"kv_branch,omitempty"`
}

func branchClient(client *http.Client, req *ChatRequest) *http.Client {
    if req.LocalKVBranch == nil && req.LocalPin == "" {
        return client
    }
    // Never replay a pinned request or local metadata to a redirect target. Do not mutate the
    // shared client: concurrent ordinary requests retain their redirect policy.
    local := *client
    local.CheckRedirect = func(*http.Request, []*http.Request) error {
        return http.ErrUseLastResponse
    }
    return &local
}

func (p *FusionMLXProvider) Chat(ctx context.Context, req *ChatRequest) (*ChatResponse, error) {
    req.Model = p.canonicalizeModelID(req.Model)
    release, ok := p.tryInFlightAcquire()
    if !ok {
        slog.Info("local slot full, chat diverting to cloud", "model", req.Model, "in_flight", p.InFlight(), "max", p.maxConcurrent)
        return nil, ErrLocalSlotFull
    }
    defer release()

    body, err := json.Marshal(FusionMLXChatRequest{ChatRequest: req, KVBranch: req.LocalKVBranch})
    if err != nil {
        return nil, fmt.Errorf("marshal chat request: %w", err)
    }

    httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/v1/chat/completions", bytes.NewReader(body))
    if err != nil {
        return nil, fmt.Errorf("create chat request: %w", err)
    }

    httpReq.Header.Set("Content-Type", "application/json")
    if p.apiKey != "" {
        httpReq.Header.Set("Authorization", "Bearer "+p.apiKey)
    }
    if p.routeHeader != "" {
        httpReq.Header.Set(p.routeHeader, p.routeHeaderValue)
    }
    InjectFusionHeaders(ctx, httpReq)

    resp, err := branchClient(p.httpClient, req).Do(httpReq)
    if err != nil {
        return nil, fmt.Errorf("chat request failed: %w", err)
    }
    defer resp.Body.Close()

    if resp.StatusCode != http.StatusOK {
        respBody := ReadErrorBody(resp)
        return nil, fmt.Errorf("chat request returned status %d: %s", resp.StatusCode, string(respBody))
    }

    var chatResp ChatResponse
    if err := json.NewDecoder(LimitResponseReader(resp.Body)).Decode(&chatResp); err != nil {
        return nil, fmt.Errorf("decode chat response: %w", err)
    }

    return &chatResp, nil
}

func (p *FusionMLXProvider) StreamChat(ctx context.Context, req *ChatRequest) (<-chan StreamChunk, error) {
    req.Model = p.canonicalizeModelID(req.Model)
    // RR4: hard slot cap at the real Acquire point. If the local cap is
    // reached, return ErrLocalSlotFull before opening any connection so the
    // handler can divert to cloud (A4-style) instead of overflowing mlx.
    release, ok := p.tryInFlightAcquire()
    if !ok {
        slog.Info("local slot full, stream chat diverting to cloud", "model", req.Model, "in_flight", p.InFlight(), "max", p.maxConcurrent)
        return nil, ErrLocalSlotFull
    }
    defer func() {
        // release is nil after goroutine takes ownership
        if release != nil {
            release()
        }
    }()

    body, err := json.Marshal(FusionMLXChatRequest{ChatRequest: req, KVBranch: req.LocalKVBranch})
    if err != nil {
        return nil, fmt.Errorf("marshal stream chat request: %w", err)
    }

    httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/v1/chat/completions", bytes.NewReader(body))
    if err != nil {
        return nil, fmt.Errorf("create stream chat request: %w", err)
    }

    httpReq.Header.Set("Content-Type", "application/json")
    if p.apiKey != "" {
        httpReq.Header.Set("Authorization", "Bearer "+p.apiKey)
    }
    if p.routeHeader != "" {
        httpReq.Header.Set(p.routeHeader, p.routeHeaderValue)
    }
    InjectFusionHeaders(ctx, httpReq)

    // R3 (audit): stream path uses the unbounded-timeout client so long local
    // generation is not truncated at 120s; TTFB still bounded by the cloned
    // transport's ResponseHeaderTimeout.
    resp, err := branchClient(p.streamHTTPClient, req).Do(httpReq)
    if err != nil {
        return nil, fmt.Errorf("stream chat request failed: %w", err)
    }

    if resp.StatusCode != http.StatusOK {
        respBody := ReadErrorBody(resp)
        resp.Body.Close()
        return nil, fmt.Errorf("stream chat returned status %d: %s", resp.StatusCode, string(respBody))
    }

    ch := make(chan StreamChunk, 64)
    goroutineRelease := release
    release = nil // goroutine takes ownership

    safego.Go("fusion_mlx_stream_chat", func() {
        defer close(ch)
        defer goroutineRelease()
        defer resp.Body.Close()

        // RR8: ctx-watcher closes resp.Body on client cancel, unblocking the
        // body.Read inside parseSSEStream. A stalled local engine keeps Read
        // blocked — ctx.Done() is only checked on the send arm (after a Read
        // returns), so a stall that never delivers a byte hangs the goroutine,
        // leaks the connection, and holds the local slot. Closing the body
        // forces an immediate read error and a clean exit + slot release.
        // Mirrors node_adapter.go.
        stopBodyWatch := make(chan struct{})
        defer close(stopBodyWatch)
        safego.Go("fusion_mlx_stream_chat_cancel_watch", func() {
            select {
            case <-ctx.Done():
                slog.Debug("fusion-mlx stream chat canceled by client, closing body", "error", ctx.Err())
                resp.Body.Close()
            case <-stopBodyWatch:
            }
        })

        parseSSEStream(ctx, resp.Body, ch)
    })

    return ch, nil
}

// Messages implements MessagesProvider (issue #188). fusion-mlx serves a
// native /v1/messages endpoint with Anthropic SSE, so this is a direct
// passthrough — no OpenAI conversion. Without this, the gateway's
// /v1/messages handler fell back to AnthropicToOpenAIChatRequest and
// returned OpenAI SSE, which Claude Code could not parse ("Streaming
// response ended before any complete data was received").
func (p *FusionMLXProvider) Messages(ctx context.Context, req *AnthropicRequest) (*AnthropicResponse, error) {
    req.Model = p.canonicalizeModelID(req.Model)
    release, ok := p.tryInFlightAcquire()
    if !ok {
        slog.Info("local slot full, messages diverting to cloud", "model", req.Model, "in_flight", p.InFlight(), "max", p.maxConcurrent)
        return nil, ErrLocalSlotFull
    }
    defer release()

    req.Stream = false
    body, err := json.Marshal(req)
    if err != nil {
        return nil, fmt.Errorf("marshal messages request: %w", err)
    }

    httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/v1/messages", bytes.NewReader(body))
    if err != nil {
        return nil, fmt.Errorf("create messages request: %w", err)
    }

    p.setAnthropicHeaders(httpReq)
    InjectFusionHeaders(ctx, httpReq)

    resp, err := p.httpClient.Do(httpReq)
    if err != nil {
        return nil, fmt.Errorf("messages request failed: %w", err)
    }
    defer resp.Body.Close()

    if resp.StatusCode != http.StatusOK {
        respBody := ReadErrorBody(resp)
        return nil, fmt.Errorf("messages request returned status %d: %s", resp.StatusCode, string(respBody))
    }

    var antResp AnthropicResponse
    if err := json.NewDecoder(LimitResponseReader(resp.Body)).Decode(&antResp); err != nil {
        return nil, fmt.Errorf("decode messages response: %w", err)
    }

    return &antResp, nil
}

// StreamMessages implements MessagesProvider (issue #188). Streams native
// Anthropic SSE from fusion-mlx /v1/messages — no OpenAI conversion.
func (p *FusionMLXProvider) StreamMessages(ctx context.Context, req *AnthropicRequest) (<-chan AnthropicStreamEvent, error) {
    req.Model = p.canonicalizeModelID(req.Model)
    release, ok := p.tryInFlightAcquire()
    if !ok {
        slog.Info("local slot full, stream messages diverting to cloud", "model", req.Model, "in_flight", p.InFlight(), "max", p.maxConcurrent)
        return nil, ErrLocalSlotFull
    }
    defer func() {
        if release != nil {
            release()
        }
    }()

    req.Stream = true
    body, err := json.Marshal(req)
    if err != nil {
        return nil, fmt.Errorf("marshal stream messages request: %w", err)
    }

    httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/v1/messages", bytes.NewReader(body))
    if err != nil {
        return nil, fmt.Errorf("create stream messages request: %w", err)
    }

    p.setAnthropicHeaders(httpReq)
    InjectFusionHeaders(ctx, httpReq)

    resp, err := p.streamHTTPClient.Do(httpReq)
    if err != nil {
        return nil, fmt.Errorf("stream messages request failed: %w", err)
    }

    if resp.StatusCode != http.StatusOK {
        respBody := ReadErrorBody(resp)
        resp.Body.Close()
        return nil, fmt.Errorf("stream messages returned status %d: %s", resp.StatusCode, string(respBody))
    }

    ch := make(chan AnthropicStreamEvent, 64)
    goroutineRelease := release
    release = nil

    safego.Go("fusion_mlx_stream_messages", func() {
        defer close(ch)
        defer goroutineRelease()
        defer resp.Body.Close()

        stopBodyWatch := make(chan struct{})
        defer close(stopBodyWatch)
        safego.Go("fusion_mlx_stream_messages_cancel_watch", func() {
            select {
            case <-ctx.Done():
                slog.Debug("fusion-mlx stream messages canceled by client, closing body", "error", ctx.Err())
                resp.Body.Close()
            case <-stopBodyWatch:
            }
        })

        parseAnthropicStreamEvents(ctx, resp.Body, ch)
    })

    return ch, nil
}

// setAnthropicHeaders sets the Anthropic-style auth headers for /v1/messages.
// fusion-mlx accepts x-api-key (Anthropic convention) in addition to
// Authorization: Bearer (OpenAI convention) used by Chat/StreamChat.
func (p *FusionMLXProvider) setAnthropicHeaders(req *http.Request) {
    req.Header.Set("Content-Type", "application/json")
    if p.apiKey != "" {
        req.Header.Set("x-api-key", p.apiKey)
    }
    req.Header.Set("anthropic-version", "2023-06-01")
    if p.routeHeader != "" {
        req.Header.Set(p.routeHeader, p.routeHeaderValue)
    }
}

func (p *FusionMLXProvider) Embedding(ctx context.Context, req *EmbeddingRequest) (*EmbeddingResponse, error) {
    req.Model = p.canonicalizeModelID(req.Model)
    release, ok := p.tryInFlightAcquire()
    if !ok {
        slog.Info("local slot full, embedding diverting to cloud", "model", req.Model, "in_flight", p.InFlight(), "max", p.maxConcurrent)
        return nil, ErrLocalSlotFull
    }
    defer release()

    body, err := json.Marshal(req)
    if err != nil {
        return nil, fmt.Errorf("marshal embedding request: %w", err)
    }

    httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/v1/embeddings", bytes.NewReader(body))
    if err != nil {
        return nil, fmt.Errorf("create embedding request: %w", err)
    }

    httpReq.Header.Set("Content-Type", "application/json")
    if p.apiKey != "" {
        httpReq.Header.Set("Authorization", "Bearer "+p.apiKey)
    }
    if p.routeHeader != "" {
        httpReq.Header.Set(p.routeHeader, p.routeHeaderValue)
    }
    InjectFusionHeaders(ctx, httpReq)

    resp, err := p.httpClient.Do(httpReq)
    if err != nil {
        return nil, fmt.Errorf("embedding request failed: %w", err)
    }
    defer resp.Body.Close()

    if resp.StatusCode != http.StatusOK {
        respBody := ReadErrorBody(resp)
        return nil, fmt.Errorf("embedding returned status %d: %s", resp.StatusCode, string(respBody))
    }

    var embResp EmbeddingResponse
    if err := json.NewDecoder(LimitResponseReader(resp.Body)).Decode(&embResp); err != nil {
        return nil, fmt.Errorf("decode embedding response: %w", err)
    }

    return &embResp, nil
}

func (p *FusionMLXProvider) Rerank(ctx context.Context, req *RerankRequest) (*RerankResponse, error) {
    req.Model = p.canonicalizeModelID(req.Model)
    release, ok := p.tryInFlightAcquire()
    if !ok {
        slog.Info("local slot full, rerank diverting to cloud", "model", req.Model, "in_flight", p.InFlight(), "max", p.maxConcurrent)
        return nil, ErrLocalSlotFull
    }
    defer release()

    body, err := json.Marshal(req)
    if err != nil {
        return nil, fmt.Errorf("marshal rerank request: %w", err)
    }

    httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/v1/rerank", bytes.NewReader(body))
    if err != nil {
        return nil, fmt.Errorf("create rerank request: %w", err)
    }

    httpReq.Header.Set("Content-Type", "application/json")
    if p.apiKey != "" {
        httpReq.Header.Set("Authorization", "Bearer "+p.apiKey)
    }
    if p.routeHeader != "" {
        httpReq.Header.Set(p.routeHeader, p.routeHeaderValue)
    }
    InjectFusionHeaders(ctx, httpReq)

    resp, err := p.httpClient.Do(httpReq)
    if err != nil {
        return nil, fmt.Errorf("rerank request failed: %w", err)
    }
    defer resp.Body.Close()

    if resp.StatusCode != http.StatusOK {
        respBody := ReadErrorBody(resp)
        return nil, fmt.Errorf("rerank returned status %d: %s", resp.StatusCode, string(respBody))
    }

    var rerankResp RerankResponse
    if err := json.NewDecoder(LimitResponseReader(resp.Body)).Decode(&rerankResp); err != nil {
        return nil, fmt.Errorf("decode rerank response: %w", err)
    }

    return &rerankResp, nil
}

func (p *FusionMLXProvider) ListModels(ctx context.Context) ([]ModelInfo, error) {
    req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.baseURL+"/v1/models", nil)
    if err != nil {
        return nil, fmt.Errorf("create list models request: %w", err)
    }

    if p.apiKey != "" {
        req.Header.Set("Authorization", "Bearer "+p.apiKey)
    }
    if p.routeHeader != "" {
        req.Header.Set(p.routeHeader, p.routeHeaderValue)
    }
    InjectFusionHeaders(ctx, req)

    resp, err := p.httpClient.Do(req)
    if err != nil {
        return nil, fmt.Errorf("list models failed: %w", err)
    }
    defer resp.Body.Close()

    if resp.StatusCode != http.StatusOK {
        respBody := ReadErrorBody(resp)
        return nil, fmt.Errorf("list models returned status %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
    }

    var listResp struct {
        Data []ModelInfo `json:"data"`
    }
    if err := json.NewDecoder(LimitResponseReader(resp.Body)).Decode(&listResp); err != nil {
        return nil, fmt.Errorf("decode models response: %w", err)
    }

    return listResp.Data, nil
}

// ReverseProxy returns a cached httputil.ReverseProxy that forwards arbitrary
// paths to fusion-mlx verbatim (path/query/body/SSE preserved), injecting the
// gateway's Authorization + X-Fusion-Route credentials so fusion-mlx's
// route_guard admits the request (#30: admin fine-tune API proxy). Built
// lazily once; the Director only rewrites scheme/host, leaving the path intact
// so /admin/api/fine-tune/* maps 1:1 to the backend.
func (p *FusionMLXProvider) ReverseProxy() *httputil.ReverseProxy {
    if p.reverseProxyOnce.CompareAndSwap(false, true) {
        parsedURL, err := url.Parse(p.baseURL)
        if err != nil {
            slog.Error("fusion-mlx reverse proxy: invalid base_url, falling back to 127.0.0.1:11434", "base_url", p.baseURL, "error", err)
            parsedURL, _ = url.Parse("http://127.0.0.1:11434")
        }
        p.reverseProxy = &httputil.ReverseProxy{
            Director:      p.proxyDirector(parsedURL),
            Transport:     p.httpClient.Transport,
            FlushInterval: -1,
            ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
                slog.Error("fusion-mlx reverse proxy error", "method", r.Method, "path", r.URL.Path, "error", err)
                http.Error(w, fmt.Sprintf("fusion-mlx proxy error: %v", err), http.StatusBadGateway)
            },
        }
        slog.Info("fusion-mlx reverse proxy ready", "base_url", parsedURL.String())
    }
    return p.reverseProxy
}

// proxyDirector returns a Director that rewrites scheme/host to the backend and
// injects the gateway credentials. The request path is untouched.
func (p *FusionMLXProvider) proxyDirector(backend *url.URL) func(*http.Request) {
    return func(req *http.Request) {
        req.URL.Scheme = backend.Scheme
        req.URL.Host = backend.Host
        req.Host = backend.Host

        if p.apiKey != "" {
            req.Header.Set("Authorization", "Bearer "+p.apiKey)
        }
        if p.routeHeader != "" {
            req.Header.Set(p.routeHeader, p.routeHeaderValue)
        }
        if _, ok := req.Header["User-Agent"]; !ok {
            req.Header.Set("User-Agent", "fusion-gateway/mlx-proxy")
        }
        InjectFusionHeaders(req.Context(), req)
    }
}

// Cancel signals a stream cancellation. It MUST NOT touch the in-flight
// counter: StreamChat hands the single release to its forward goroutine via
// `defer goroutineRelease()`, and ctx-cancel propagates to resp.Body (the
// request is built with NewRequestWithContext), so the goroutine exits and
// releases the slot on its own. A manual decrement here would double-release
// — the counter underflows to negative, silently bypassing the P5
// max_concurrent gate (negative < max → never limited) on every subsequent
// cancel (#97/#102 slot-leak root cause). Idle GC after cancel is already
// covered by StartIdleGCTimer, so this is a no-op signal for traceability.
func (p *FusionMLXProvider) Cancel(requestID string) {
    slog.Info("fusion-mlx stream cancel signaled", "request_id", requestID, "in_flight", p.inFlightCounter.Load())
}

func (p *FusionMLXProvider) SafeGC() {
    if p.inFlightCounter.Load() != 0 {
        slog.Warn("skip gc: in-flight requests exist", "count", p.inFlightCounter.Load())
        return
    }

    if !p.gcPending.CompareAndSwap(true, false) {
        slog.Debug("skip gc: gcPending flag not set or already consumed")
        return
    }

    slog.Info("triggering safe gc on fusion-mlx")

    ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
    defer cancel()

    req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/api/v1/gc", nil)
    if err != nil {
        slog.Error("create gc request failed", "error", err)
        return
    }

    resp, err := p.httpClient.Do(req)
    if err != nil {
        slog.Error("gc request failed", "error", err)
        return
    }
    defer resp.Body.Close()

    p.lastGCTime.Store(time.Now().Unix())

    if resp.StatusCode == http.StatusOK {
        slog.Info("gc completed successfully")
    } else {
        slog.Warn("gc returned non-ok status", "status", resp.StatusCode)
    }
}

func (p *FusionMLXProvider) TriggerGCWhenIdle() {
    if !p.gcPending.CompareAndSwap(false, true) {
        slog.Info("gc already queued, skipping")
        return
    }
    slog.Info("gc queued, will execute when in-flight reaches zero", "in_flight", p.inFlightCounter.Load())

    safego.Go("fusion_mlx_gc_queue", func() {
        ticker := time.NewTicker(500 * time.Millisecond)
        defer ticker.Stop()
        timeout := time.After(5 * time.Minute)

        for {
            select {
            case <-ticker.C:
                if p.inFlightCounter.Load() == 0 {
                    p.SafeGC()
                    return
                }
            case <-timeout:
                slog.Warn("gc queue timed out after 5 minutes, clearing pending flag")
                p.gcPending.Store(false)
                return
            }
        }
    })
}

func (p *FusionMLXProvider) StartIdleGCTimer(stopCh <-chan struct{}) {
    if !p.cfg.Enabled {
        return
    }

    idleThreshold := p.cfg.MinIdleSinceLastGC
    if idleThreshold == 0 {
        idleThreshold = 5 * time.Minute
    }

    checkInterval := idleThreshold / 2
    if checkInterval < 10*time.Second {
        checkInterval = 10 * time.Second
    }

    // H3: long-lived idle-GC ticker — restart on panic so a single panic does
    // not permanently stop idle memory reclamation (UMA grows until restart).
    safego.GoRestart("fusion_mlx_idle_gc", func() {
        ticker := time.NewTicker(checkInterval)
        defer ticker.Stop()

        var idleSince time.Time

        for {
            select {
            case <-stopCh:
                slog.Info("idle gc timer stopped")
                return
            case <-ticker.C:
                if p.inFlightCounter.Load() == 0 {
                    if idleSince.IsZero() {
                        idleSince = time.Now()
                    } else if time.Since(idleSince) >= idleThreshold {
                        lastGC := time.Unix(p.lastGCTime.Load(), 0)
                        if time.Since(lastGC) >= idleThreshold {
                            slog.Info("idle gc timer triggered", "idle_duration", time.Since(idleSince))
                            p.SafeGC()
                        }
                        idleSince = time.Time{}
                    }
                } else {
                    idleSince = time.Time{}
                }
            }
        }
    })
}
