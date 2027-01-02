package server

import (
    "context"
    "encoding/json"
    "fmt"
    "io"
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
    "github.com/fusion-gateway/fusion-gateway/internal/safego"
)

// appendUniqueStrings appends values to dst, skipping ones already present
// (#447 dedupe merge).
func appendUniqueStrings(dst []string, values ...string) []string {
    for _, v := range values {
        found := false
        for _, existing := range dst {
            if existing == v {
                found = true
                break
            }
        }
        if !found {
            dst = append(dst, v)
        }
    }
    return dst
}

// listModelsPerProviderTimeout bounds each provider's ListModels call so a
// single unreachable cloud backend cannot stall the /v1/models endpoint.
const listModelsPerProviderTimeout = 3 * time.Second

// listModelsCloudProviderTimeout bounds cloud backends only (#914): the
// legacy 3s per-provider budget matched clients' /v1/models health deadline
// (fusion-code times out at 3s), so one unreachable cloud backend stalled
// every local health probe to exactly that deadline. Cloud catalogs are not
// on the critical path for local-first clients — serve local models after
// the shorter window and log the skipped provider.
const listModelsCloudProviderTimeout = 1 * time.Second

// cachedLocalModels (#940) is satisfied by local providers that keep a
// last-known model catalog (fusion-mlx). When the live listing fails, the
// merged /v1/models response serves this cache instead of dropping the
// provider's entries.
type cachedLocalModels interface {
    CachedModelInfos() []adapter.ModelInfo
}

func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
    ctx := adapter.WithFusionHeaders(r.Context(), r)
    snap := config.SnapshotFromContext(ctx)

    providerNames := s.pool.ListProviders()

    // mode=local: only return models from local providers (fusion-mlx/kb/hub),
    // so a downstream health check never waits on slow cloud backends.
    if snap.Config.Routing.Mode == "local" {
        localOnly := make([]string, 0, len(providerNames))
        for _, name := range providerNames {
            if s.pool.IsLocalProvider(name) {
                localOnly = append(localOnly, name)
            }
        }
        slog.Debug("mode=local, listing only local providers", "total", len(providerNames), "local", len(localOnly))
        providerNames = localOnly
    }

    models := s.listModelsConcurrent(ctx, providerNames)

    // #447: every enabled anthropic-type backend self-reports the same
    // claude-* catalog, so the raw aggregation carried ~10 identical entries
    // per claude id. Dedupe by bare id server-side: first entry keeps its
    // qualified form (what a client sends to pin the provider), later entries
    // only merge their backend name into available_backends.
    byID := make(map[string]int, len(models))
    deduped := make([]adapter.ModelInfo, 0, len(models))
    rawCount := len(models)
    for _, m := range models {
        if idx, ok := byID[m.ID]; ok {
            deduped[idx].AvailableBackends = appendUniqueStrings(deduped[idx].AvailableBackends, m.AvailableBackends...)
            continue
        }
        byID[m.ID] = len(deduped)
        deduped = append(deduped, m)
    }
    models = deduped
    slog.Debug("models deduped across backends", "raw", rawCount, "deduped", len(models))

    // #501: the merged list must not advertise both spellings of the same
    // weights. fusion-mlx's registry uses dash-normalized ids ("/" -> "--");
    // a resident model loaded under a raw slash-spelled request id appears as
    // an extra entry, so clients saw both forms and either choice loaded a
    // second copy of the weights (mlx_memory_overload false positive). Drop
    // the slash-form entry when its dash twin exists; canonical = dash form,
    // matching the FusionMLXProvider request canonicalization.
    before := len(models)
    models = dedupeAliasModels(models)
    if len(models) != before {
        slog.Info("models endpoint: dropped slash-form alias duplicates", "before", before, "after", len(models))
    }

    // #447: routing-level ids (routing.cloud_models, e.g. glm-5 resolvable
    // via models.supply) never appear in any provider's ListModels — their
    // anthropic-type backend reports the standard claude-* catalog instead —
    // so the shell model picker could not offer the very model shell chat
    // routes to by default. Surface them as first-class owned_by="cloud"
    // entries (engine_type omitted: no modality/capabilities to derive from).
    for _, id := range snap.Config.Routing.CloudModels {
        if id == "" {
            continue
        }
        if _, ok := byID[id]; ok {
            continue
        }
        byID[id] = len(models)
        models = append(models, adapter.ModelInfo{
            ID:      id,
            Object:  "model",
            OwnedBy: "cloud",
        })
        slog.Debug("models endpoint: added routing.cloud_models entry", "model", id)
    }

    // Mark Loaded on models actually resident in a local engine. The
    // authoritative source is fusion-mlx /health `loaded_models` (ModelSet
    // reflects /v1/models, which lists registered — not necessarily loaded —
    // models, so it cannot distinguish servable from merely catalogued, #59).
    loadedSet := map[string]bool{}
    healthOK := false
    if mlx := s.pool.GetFusionMLX(); mlx != nil {
        detail := mlx.HealthDetail(ctx)
        for _, id := range detail.LoadedModels {
            loadedSet[id] = true
        }
        if detail.FetchError != nil {
            slog.Warn("models endpoint: fusion-mlx health detail failed, loaded flags may be stale", "error", detail.FetchError)
        } else {
            healthOK = true
        }
    }
    for i := range models {
        // #940: when the health probe failed (engine restart rotated its
        // key), keep whatever Loaded flag the entry already carried — a
        // live-listing fallback serves cache-stamped flags, and wiping them
        // here would downgrade resident models to "merely catalogued".
        if healthOK {
            models[i].Loaded = loadedSet[models[i].ID]
        }
        // #245: derive the cross-project engine_type alias so downstream
        // chat-model filters (cowork _is_chat_model) classify on real
        // engine metadata instead of degrading to "everything is chat".
        models[i].EngineType = adapter.NormalizedEngineType(models[i])
    }

    // Order models so local (owned_by="local") models precede cloud models,
    // and within local, loaded models precede unloaded ones; alphabetical by
    // ID within each tier. Cloud providers sit at the top of config `backends:`,
    // so without this sort their models dominate the head of the response and
    // mask which models are actually served locally (#108 observation 2).
    sort.SliceStable(models, func(i, j int) bool {
        return modelListLess(models[i], models[j])
    })

    // §13.3: models.aliases surface as synthetic list entries so clients
    // can discover them (AC16): id = the alias the client sends, qualified
    // form = the resolution target. Appended AFTER the sort so real
    // provider entries keep their local-first ordering; aliases sort to
    // the tail alphabetically.
    aliases := make([]adapter.ModelInfo, 0, len(snap.Config.Models.Aliases))
    for alias := range snap.Config.Models.Aliases {
        // #447: an alias that collides with a real model id would re-add the
        // duplicate the dedupe above just removed.
        if _, ok := byID[alias]; ok {
            continue
        }
        res := config.ResolveModel(alias, snap.Config.Backends, snap.Config.Models)
        aliases = append(aliases, adapter.ModelInfo{
            ID:          alias,
            Object:      "model",
            OwnedBy:     "alias",
            Backend:     res.Backend,
            QualifiedID: res.Qualified(),
        })
    }
    sort.Slice(aliases, func(i, j int) bool { return aliases[i].ID < aliases[j].ID })
    models = append(models, aliases...)

    // #787: Claude Code resolves model ids against this listing; its
    // 1M-context beta path sends "<model>[1m]" and rejects the id with
    // [claude-code:unrecognized_model] when the listing lacks that spelling.
    // Advertise a "[1m]" variant per listed model, but only for Anthropic
    // clients (anthropic-version header) so OpenAI-format consumers (shell
    // picker, dashboards) keep the uncluttered list. Chat-plane resolution
    // strips the suffix (config.ResolveModel), so listed ⇒ callable holds.
    // Placed before the #597 per-key filter: restricted keys drop variants
    // whose base id is not in their allowlist, master/unrestricted keys see
    // them all.
    if r.Header.Get("anthropic-version") != "" {
        variants := make([]adapter.ModelInfo, 0, len(models))
        for _, m := range models {
            if m.OwnedBy == "alias" {
                continue
            }
            if _, ok := byID[m.ID+"[1m]"]; ok {
                continue
            }
            variants = append(variants, adapter.ModelInfo{
                ID:      m.ID + "[1m]",
                Object:  "model",
                OwnedBy: m.OwnedBy,
                Loaded:  m.Loaded,
            })
        }
        models = append(models, variants...)
        slog.Debug("models endpoint: advertised [1m] context variants for anthropic client", "added", len(variants))
    }

    // #597: per-key catalog filtering. A restricted key (allowed_models set)
    // must not see models it can never call — the list is an information
    // surface (model inventory, embedded model names) and keys baked into
    // publicly downloadable bundles hold it. Uses the SAME matcher as the
    // inference path (CheckModelAllowlist) so listed ⇒ callable and a
    // 403-model is never listed. Master and unrestricted keys keep the full
    // list; shell-session principals carry no KeyConfig and are unaffected.
    if p := middleware.PrincipalFromContext(r.Context()); p != nil && !p.IsMaster && p.KeyConfig != nil && len(p.KeyConfig.AllowedModels) > 0 {
        filtered := make([]adapter.ModelInfo, 0, len(models))
        for _, m := range models {
            id := m.ID
            // An alias is callable when its RESOLUTION TARGET is allowed,
            // not the alias spelling itself.
            if m.OwnedBy == "alias" && m.QualifiedID != "" {
                id = m.QualifiedID
            }
            if middleware.CheckModelAllowlist(r, id) {
                filtered = append(filtered, m)
            }
        }
        slog.Debug("models endpoint: filtered by key allowlist",
            "key", p.KeyConfig.Name, "before", len(models), "after", len(filtered))
        models = filtered
    }

    w.Header().Set("Content-Type", "application/json")
    _ = json.NewEncoder(w).Encode(map[string]interface{}{
        "object": "list",
        "data":   models,
    })
}

// dedupeAliasModels (#501) drops slash-form model ids whose dash-normalized
// twin ("/" replaced by "--") also appears in the list. The dash form is the
// engine registry's canonical spelling; the slash form only exists as a
// load-time residue and must not be advertised to clients. Ids without a
// dash twin (cloud catalogs, genuinely slash-keyed backends) pass through.
func dedupeAliasModels(models []adapter.ModelInfo) []adapter.ModelInfo {
    dashTwins := make(map[string]bool, len(models))
    for _, m := range models {
        if strings.Contains(m.ID, "--") {
            dashTwins[m.ID] = true
        }
    }
    out := make([]adapter.ModelInfo, 0, len(models))
    for _, m := range models {
        if strings.Contains(m.ID, "/") {
            normalized := strings.ReplaceAll(m.ID, "/", "--")
            if dashTwins[normalized] {
                continue
            }
        }
        out = append(out, m)
    }
    return out
}

// modelListLess is the comparator for the /v1/models ordering (#108). Local
// models (owned_by="local") outrank cloud; loaded local models outrank
// unloaded local; otherwise alphabetical by ID. It is total only over the
// (local-vs-cloud, loaded-vs-unloaded, id) key tuple, so sort.SliceStable
// keeps equal-tier entries in provider-arrival order.
func modelListLess(a, b adapter.ModelInfo) bool {
    aLocal := a.OwnedBy == "local"
    bLocal := b.OwnedBy == "local"
    if aLocal != bLocal {
        return aLocal
    }
    if aLocal {
        if a.Loaded != b.Loaded {
            return a.Loaded
        }
    }
    return a.ID < b.ID
}

// modelsCatalogStore (#1037): per-provider last-known model listing. On a
// failed live listing the store serves the last successful one so a
// marginal backend cannot churn the merged catalog. Providers with no
// prior successful listing stay skipped (#29 behavior unchanged).
type modelsCatalogStore struct {
	mu         sync.RWMutex
	byProvider map[string][]adapter.ModelInfo
}

func newModelsCatalogStore() *modelsCatalogStore {
	return &modelsCatalogStore{byProvider: make(map[string][]adapter.ModelInfo)}
}

func (m *modelsCatalogStore) set(provider string, models []adapter.ModelInfo) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.byProvider[provider] = models
}

func (m *modelsCatalogStore) get(provider string) ([]adapter.ModelInfo, bool) {
	if m == nil {
		return nil, false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	models, ok := m.byProvider[provider]
	return models, ok
}

// listModelsConcurrent fans out ListModels across providers with a per-provider
// timeout. Failed or timed-out providers are skipped (logged at Warn) so the
// fast local models are never blocked by a slow/unreachable cloud backend, but
// a misconfigured/route-rejected backend still surfaces visibly (#29, Rule 12).
func (s *Server) listModelsConcurrent(ctx context.Context, names []string) []adapter.ModelInfo {
    type providerResult struct {
        name   string
        models []adapter.ModelInfo
        err    error
    }

    results := make(chan providerResult, len(names))
    var wg sync.WaitGroup

    for _, name := range names {
        wg.Add(1)
        safego.Go("server_list_models_fanout", func() {
            defer wg.Done()
            provider, ok := s.pool.Get(name)
            if !ok {
                results <- providerResult{name: name, err: fmt.Errorf("provider not found")}
                return
            }
            timeout := listModelsPerProviderTimeout
            if !s.pool.IsLocalProvider(name) {
                timeout = listModelsCloudProviderTimeout
            }
            pCtx, cancel := context.WithTimeout(ctx, timeout)
            defer cancel()
            providerModels, err := provider.ListModels(pCtx)
            if err != nil && s.pool.IsLocalProvider(name) {
                // #940: an engine restart can rotate its API key so the live
                // listing answers 401 while chat routing still serves the
                // same ids. Dropping the local provider silently emptied the
                // merged catalog of every engine-local id. Serve the last
                // known local catalog instead (stale but honest — the
                // refresh poller heals it once the key/probe works again).
                if cl, ok := provider.(cachedLocalModels); ok {
                    if cached := cl.CachedModelInfos(); len(cached) > 0 {
                        slog.Warn("list models failed for local provider, serving last known catalog",
                            "provider", name, "error", err, "cached_count", len(cached))
                        results <- providerResult{name: name, models: cached}
                        return
                    }
                }
            }
            results <- providerResult{name: name, models: providerModels, err: err}
        })
    }

    wg.Wait()
    close(results)

    models := make([]adapter.ModelInfo, 0)
    for res := range results {
        if res.err != nil {
            // #1037: serve the last known catalog for a provider whose
            // live listing just failed, so the merged catalog does not
            // flap when a marginal backend oscillates around the
            // per-provider timeout. Refreshed on the next success.
            if cached, ok := s.modelsCatalog.get(res.name); ok && len(cached) > 0 {
                slog.Warn("list models failed for provider, serving last known catalog",
                    "provider", res.name, "error", res.err, "cached_count", len(cached))
                res.models = cached
                res.err = nil
            } else {
                slog.Warn("list models failed for provider, skipping", "provider", res.name, "error", res.err)
                continue
            }
        }
        s.modelsCatalog.set(res.name, res.models)
        for _, m := range res.models {
            m.AvailableBackends = []string{res.name}
            // §13.2: explicit provider attribution — the qualified form is
            // what a client sends to pin this provider deterministically.
            m.Backend = res.name
            m.QualifiedID = res.name + "/" + m.ID
            // #940: locality marker — offline-boundary consumers filter the
            // merged catalog on this instead of probing the engine.
            m.Local = s.pool.IsLocalProvider(res.name)
            models = append(models, m)
        }
    }
    return models
}

// resolveDefaultModel backfills an empty request model (issue #28).
// Priority: routing.default_model config value, then the first model returned
// by a local provider (fusion-mlx/kb/hub) via auto-discovery. Returns "" if
// nothing usable is found, leaving the original empty model to flow on.
var recentRouteSuccessWindow = 15 * time.Minute

func (s *Server) resolveDefaultModel(ctx context.Context) (string, error) {
    snap := s.snapshot()
    if dm := strings.TrimSpace(snap.Config.Routing.DefaultModel); dm != "" {
        if resolved, err := s.resolveHealthyDefaultAlias(dm); err == nil {
            if resolved != dm {
                slog.Warn("default model switched to a recently healthy sibling", "configured", dm, "selected", resolved)
            } else {
                slog.Debug("using configured default_model", "model", dm)
            }
            return resolved, nil
        } else {
            slog.Warn("configured default model has no healthy sibling", "model", dm, "error", err)
            return "", err
        }
    }

    // Auto-discover: only query local providers so a slow/unreachable cloud
    // backend never blocks the request (mirrors the /v1/models fix in #21).
    localNames := make([]string, 0)
    for _, name := range s.pool.ListProviders() {
        if s.pool.IsLocalProvider(name) {
            localNames = append(localNames, name)
        }
    }
    if len(localNames) == 0 {
        return "", fmt.Errorf("no local provider registered for default-model auto-discovery")
    }

    models := s.listModelsConcurrent(ctx, localNames)
    if len(models) == 0 {
        return "", fmt.Errorf("default_model not configured and no local model loaded")
    }
    slog.Debug("auto-discovered default model", "model", models[0].ID, "candidates", len(models))
    return models[0].ID, nil
}

func (s *Server) handleImages(w http.ResponseWriter, r *http.Request) {
    if r.Method != http.MethodPost {
        http.Error(w, `{"error":{"message":"Method not allowed","type":"invalid_request"}}`, http.StatusMethodNotAllowed)
        return
    }

    maxBodySize := int64(s.cfg.Config.Server.MaxRequestBodySize)
    if maxBodySize <= 0 {
        maxBodySize = 5 << 20
    }
    body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodySize))
    if err != nil {
        http.Error(w, `{"error":{"message":"Failed to read request","type":"invalid_request"}}`, http.StatusBadRequest)
        return
    }
    defer r.Body.Close()

    var req adapter.ImageRequest
    if err := json.Unmarshal(body, &req); err != nil {
        slog.Error("invalid json in image request", "error", err)
        http.Error(w, `{"error":{"message":"Invalid JSON","type":"invalid_request"}}`, http.StatusBadRequest)
        return
    }

    if req.N <= 0 {
        req.N = 1
    }

    // #366: handleImages previously ignored the router entirely and always
    // resolved Routing.Fallback.CloudDefault — a local image model (FLUX/SD on
    // fusion-mlx) 400'd "Selected backend does not support image generation".
    // Decide first; when the router picks the local backend, forward the
    // buffered body verbatim to fusion-mlx /v1/images/generations.
    ctx := adapter.WithFusionHeaders(r.Context(), r)
    decision := s.router.Decide(ctx, &router.RouteRequest{Model: req.Model})
    stampRouteReceipt(ctx, w, decision)
    // #429: a Rejected decision (e.g. local-exclusive image model with the
    // local breaker open) previously fell through checkBackendAccess with an
    // empty Backend and onward to the cloud path, producing the misleading
    // 400 below. Surface the router's 503 + breaker state instead.
    if decision.Rejected {
        slog.Warn("image request blocked by route rejection", "model", req.Model, "reason", decision.Reason, "detail", decision.RejectDetail)
        writeRouteRejection(w, decision)
        return
    }
    if !s.checkBackendAccess(w, r, string(decision.Backend)) {
        return
    }
    if decision.Backend == router.LocalBackend {
        slog.Info("image request routed to local fusion-mlx backend", "model", req.Model, "reason", decision.Reason)
        s.proxyLocalWithBody(w, r, body, "images")
        return
    }

    cloudBackend := s.cfg.Config.Routing.Fallback.CloudDefault
    if cloudBackend == "" {
        cloudBackend = "openai"
    }

    provider, ok := s.pool.Get(cloudBackend)
    if !ok {
        http.Error(w, `{"error":{"message":"Image generation backend not available","type":"server_error"}}`, http.StatusServiceUnavailable)
        return
    }

    imgProvider, ok := provider.(interface {
        Images(ctx context.Context, req *adapter.ImageRequest) (*adapter.ImageResponse, error)
    })
    if !ok {
        http.Error(w, `{"error":{"message":"Selected backend does not support image generation","type":"server_error"}}`, http.StatusBadRequest)
        return
    }

    start := time.Now()
    resp, err := imgProvider.Images(r.Context(), &req)
    if err != nil {
        slog.Error("image generation failed", "provider", provider.Name(), "error", err)
        http.Error(w, `{"error":{"message":"Image generation failed","type":"server_error"}}`, http.StatusBadGateway)
        return
    }

    if logEntry := middleware.GetRequestLog(r.Context()); logEntry != nil {
        logEntry.Model = req.Model
        logEntry.ChannelName = provider.Name()
        logEntry.ChannelType = "cloud"
        logEntry.StatusCode = http.StatusOK
    }

    slog.Info("image generation completed",
        "model", req.Model,
        "provider", provider.Name(),
        "latency_ms", time.Since(start).Milliseconds(),
    )

    w.Header().Set("Content-Type", "application/json")
    _ = json.NewEncoder(w).Encode(resp)
}
