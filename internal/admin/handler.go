package admin

import (
    "crypto/rand"
    "crypto/sha256"
    "encoding/hex"
    "encoding/json"
    "fmt"
    "log/slog"
    "net/http"
    "net/url"
    "os"
    "regexp"
    "sort"
    "strconv"
    "strings"
    "sync"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/adapter"
    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/correlation"
"github.com/fusion-gateway/fusion-gateway/internal/insights"
    "github.com/fusion-gateway/fusion-gateway/internal/store"
    "gopkg.in/yaml.v3"
)

type Handler struct {
    store         store.Store
    auth          *AdminAuth
    configPath    string
    configMutex   sync.Mutex
    insights      *insights.Service
    eventRecorder insights.EventRecorder
    // correlation (#755): opt-in flywheel correlation store. nil = the
    // /admin/api/correlation/* endpoints answer 503.
    correlation correlation.Store
}

func NewHandler(st store.Store, auth *AdminAuth, configPath string) *Handler {
    return &Handler{store: st, auth: auth, configPath: configPath}
}

func (h *Handler) RegisterRoutes(mux *http.ServeMux) {
    mux.HandleFunc("/admin/api/keys", h.requireAdminRole(h.handleKeys))
    mux.HandleFunc("/admin/api/keys/", h.requireAdminRole(h.handleKeyByID))
    mux.HandleFunc("/admin/api/channels", h.requireAdminRole(h.handleChannels))
    mux.HandleFunc("/admin/api/channels/", h.requireAdminRole(h.handleChannelByID))
    mux.HandleFunc("/admin/api/logs", h.requireAdminRoleStrict(h.handleLogs))
    mux.HandleFunc("/admin/api/logs/export", h.requireAdminRoleStrict(h.handleLogsExport))
    mux.HandleFunc("/admin/api/logs/filters", h.requireAdminRoleStrict(h.handleLogsFilters))
    // #325: business-trace query — given a trace id, return every gateway
    // call record that carried it (latency, tokens, backend, errors) so one
    // cross-service trace can be reconstructed from the gateway side.
    // Strict role: same cross-project request rows as /admin/api/logs.
    mux.HandleFunc("/admin/api/traces/", h.requireAdminRoleStrict(h.handleTraceQuery))
    mux.HandleFunc("/admin/api/analytics", h.withAuth(h.handleAnalyticsOverview))
    mux.HandleFunc("/admin/api/analytics/tokens", h.withAuth(h.handleTokenStats))
    mux.HandleFunc("/admin/api/analytics/cost", h.requireAdminRoleStrict(h.handleCostStats))
    mux.HandleFunc("/admin/api/analytics/models", h.withAuth(h.handleModelStats))
    mux.HandleFunc("/admin/api/analytics/latency", h.withAuth(h.handleLatencyStats))
    mux.HandleFunc("/admin/api/analytics/errors", h.withAuth(h.handleErrorStats))
    // P3 PG-backed insights (plan §8). Strict role: these expose cross-project
    // request rows and captured payloads (EI9 — logs are admin-only strict).
    mux.HandleFunc("/admin/api/insights/latency", h.requireAdminRoleStrict(h.handleInsightsLatency))
    mux.HandleFunc("/admin/api/insights/compare", h.requireAdminRoleStrict(h.handleInsightsCompare))
    // §15.2: four-track timeline overlay. Strict role — same cross-project
    // traffic aggregation as the other insights endpoints.
    mux.HandleFunc("/admin/api/insights/timeline", h.requireAdminRoleStrict(h.handleInsightsTimeline))
    // #421: persistent Dashboard rollup (totals, cache hit rates, latency
    // percentiles, top models/backends, trend). Same strict role + reasoning
    // as the other insights endpoints.
    mux.HandleFunc("/admin/api/insights/overview", h.requireAdminRoleStrict(h.handleInsightsOverview))
    mux.HandleFunc("/admin/api/insights/slo", h.requireAdminRoleStrict(h.handleInsightsSLO))
    mux.HandleFunc("/admin/api/insights/errors", h.requireAdminRoleStrict(h.handleInsightsErrors))
    mux.HandleFunc("/admin/api/insights/spend", h.requireAdminRoleStrict(h.handleInsightsSpend))
    mux.HandleFunc("/admin/api/insights/summary", h.requireAdminRoleStrict(h.handleInsightsSummary))
    mux.HandleFunc("/admin/api/insights/rescued", h.requireAdminRoleStrict(h.handleInsightsRescued))
    mux.HandleFunc("/admin/api/insights/logs/search", h.requireAdminRoleStrict(h.handleInsightsLogSearch))
    mux.HandleFunc("/admin/api/insights/logs/", h.requireAdminRoleStrict(h.handleInsightsLogPayload))
    mux.HandleFunc("/admin/api/persistence/test", h.requireAdminRoleStrict(h.handlePersistenceTest))
    // P3b (plan §15.5): structured event stream + hardware samples. Strict
    // role: event detail can carry backend errors, samples expose the host.
    mux.HandleFunc("/admin/api/events", h.requireAdminRoleStrict(h.handleInsightsEvents))
    mux.HandleFunc("/admin/api/insights/hw-samples", h.requireAdminRoleStrict(h.handleInsightsHWSamples))
    // #752 R3/R4: spec-decode telemetry + joint traffic export (JSONL).
    mux.HandleFunc("/admin/api/insights/spec", h.requireAdminRoleStrict(h.handleInsightsSpecSamples))
    mux.HandleFunc("/admin/api/insights/export", h.requireAdminRoleStrict(h.handleInsightsExport))
    // #755 flywheel correlation layer: read-only surfaces over the opt-in
    // correlation store. Strict role: cross-tenant metadata rows.
    mux.HandleFunc("/admin/api/correlation/aggregate", h.requireAdminRoleStrict(h.handleCorrelationAggregate))
    mux.HandleFunc("/admin/api/correlation/records/", h.requireAdminRoleStrict(h.handleCorrelationRecord))
    mux.HandleFunc("/admin/api/correlation/records", h.requireAdminRoleStrict(h.handleCorrelationRecent))
    // P3b-2 (plan §15.5): anomaly detections + ack/mute lifecycle. Strict role —
    // evidence carries backend errors and host-level traffic volume.
    mux.HandleFunc("/admin/api/anomalies", h.requireAdminRoleStrict(h.handleAnomaliesList))
    mux.HandleFunc("/admin/api/anomalies/", h.requireAdminRoleStrict(h.handleAnomalyByID))
    // P3b-3 (plan §14.2/§15.5): optimization findings + apply/dismiss. Strict
    // role — apply rewrites routing config (models.supply), evidence exposes
    // traffic splits.
    mux.HandleFunc("/admin/api/optimization/findings", h.requireAdminRoleStrict(h.handleOptimizationFindingsList))
    mux.HandleFunc("/admin/api/optimization/findings/", h.requireAdminRoleStrict(h.handleOptimizationFindingByID))
    // P3b-3c (plan §15.3/§15.5): periodic Markdown reports. Strict role —
    // content aggregates cross-project traffic, cost and anomaly evidence.
    mux.HandleFunc("/admin/api/reports", h.requireAdminRoleStrict(h.handleReportsList))
    mux.HandleFunc("/admin/api/reports/generate", h.requireAdminRoleStrict(h.handleReportGenerate))
    mux.HandleFunc("/admin/api/reports/", h.requireAdminRoleStrict(h.handleReportByID))
    // #326: per-(app, scenario, model) usage aggregation. Strict role — rows
    // carry per-key cost and traffic volume (same sensitivity as logs, EI9).
    mux.HandleFunc("/admin/api/usage/aggregate", h.requireAdminRoleStrict(h.handleUsageAggregate))
    mux.HandleFunc("/admin/api/analytics/profit", h.withAuth(h.handleProfitStats))
    mux.HandleFunc("/admin/api/dashboard", h.withAuth(h.handleDashboard))
    mux.HandleFunc("/admin/api/quota/", h.requireAdminRole(h.handleQuota))
    mux.HandleFunc("/admin/api/config/routing", h.requireAdminRole(h.handleRoutingConfig))
    mux.HandleFunc("/admin/api/config/backends", h.requireAdminRole(h.handleBackendsConfig))
    mux.HandleFunc("/admin/api/config/backends/", h.requireAdminRole(h.handleBackendByName))
    mux.HandleFunc("/admin/api/config/full", h.requireAdminRole(h.handleFullConfig))
    mux.HandleFunc("/admin/api/config/server", h.requireAdminRole(h.handleServerConfig))
    mux.HandleFunc("/admin/api/config/auth", h.requireAdminRole(h.handleAuthConfig))
    mux.HandleFunc("/admin/api/config/models", h.requireAdminRole(h.handleModelsConfig))
    mux.HandleFunc("/admin/api/config/rate-limit", h.requireAdminRole(h.handleRateLimitConfig))
    mux.HandleFunc("/admin/api/config/retry", h.requireAdminRole(h.handleRetryConfig))
    mux.HandleFunc("/admin/api/config/negotiation", h.requireAdminRole(h.handleNegotiationConfig))
    mux.HandleFunc("/admin/api/config/cache", h.requireAdminRole(h.handleCacheConfig))
    mux.HandleFunc("/admin/api/config/cost-markup", h.requireAdminRole(h.handleCostMarkupConfig))
    mux.HandleFunc("/admin/api/config/pii", h.requireAdminRole(h.handlePIIConfig))
    mux.HandleFunc("/admin/api/config/cloud-routing", h.requireAdminRole(h.handleCloudRoutingConfig))
    mux.HandleFunc("/admin/api/config/hardware", h.requireAdminRole(h.handleHardwareConfig))
    mux.HandleFunc("/admin/api/config/tokenizer", h.requireAdminRole(h.handleTokenizerConfig))
    mux.HandleFunc("/admin/api/config/observability", h.requireAdminRole(h.handleObservabilityConfig))
    mux.HandleFunc("/admin/api/config/cors", h.requireAdminRole(h.handleCORSConfig))
    mux.HandleFunc("/admin/api/config/hot-reload", h.requireAdminRole(h.handleHotReloadConfig))
    mux.HandleFunc("/admin/api/config/cluster", h.requireAdminRole(h.handleClusterConfig))
    mux.HandleFunc("/admin/api/config/realtime", h.requireAdminRole(h.handleRealtimeConfig))
    mux.HandleFunc("/admin/api/config/admin", h.requireAdminRole(h.handleAdminConfig))
    mux.HandleFunc("/admin/api/config/oidc", h.requireAdminRole(h.handleOIDCConfig))
    mux.HandleFunc("/admin/api/config/rbac", h.requireAdminRole(h.handleRBACConfig))
    mux.HandleFunc("/admin/api/config/semantic-cache", h.requireAdminRole(h.handleSemanticCacheConfig))
    mux.HandleFunc("/admin/api/config/prompt-injection", h.requireAdminRole(h.handlePromptInjectionConfig))
    mux.HandleFunc("/admin/api/config/batch", h.requireAdminRole(h.handleBatchConfig))
    mux.HandleFunc("/admin/api/config/store", h.requireAdminRole(h.handleStoreConfig))
    mux.HandleFunc("/admin/api/config/validation", h.requireAdminRole(h.handleValidationConfig))
    mux.HandleFunc("/admin/api/config/persistence", h.requireAdminRole(h.handlePersistenceConfig))
    slog.Info("admin API routes registered")
}

func (h *Handler) withAuth(next http.HandlerFunc) http.HandlerFunc {
    return func(w http.ResponseWriter, r *http.Request) {
        token := extractBearerToken(r)
        if token == "" {
            writeError(w, http.StatusUnauthorized, "missing authorization token")
            return
        }
        claims, err := h.auth.ValidateToken(token)
        if err != nil {
            slog.Warn("admin API auth failed", "error", err, "path", r.URL.Path)
            writeError(w, http.StatusUnauthorized, "invalid token")
            return
        }
        ctx := WithAdminContext(r.Context(), claims)
        next.ServeHTTP(w, r.WithContext(ctx))
    }
}

// requireAdminRole wraps withAuth and rejects non-admin roles for write operations.
func (h *Handler) requireAdminRole(next http.HandlerFunc) http.HandlerFunc {
    return h.withAuth(func(w http.ResponseWriter, r *http.Request) {
        if r.Method == http.MethodGet {
            next.ServeHTTP(w, r)
            return
        }
        claims := GetAdminClaims(r.Context())
        if claims == nil || claims.Role != "admin" {
            slog.Warn("config write rejected for non-admin role", "role", func() string { if claims != nil { return claims.Role }; return "" }(), "path", r.URL.Path, "method", r.Method)
            writeError(w, http.StatusForbidden, "admin role required for configuration changes")
            return
        }
        next.ServeHTTP(w, r)
    })
}

// requireAdminRoleStrict wraps withAuth and rejects non-admin roles on ALL
// methods, including GET. EI9: logs and cost endpoints return sensitive data
// (RequestLog carries api_key_name, prompt fragments, route_reason; cost
// carries per-key billing detail). The plain requireAdminRole only gates
// non-GET, so a viewer (read-only dashboard role) could GET /admin/api/logs and
// read every key's prompts. A viewer must see only desensitized aggregates, not
// raw logs/cost — so these read endpoints need the same admin-only gate as
// writes.
func (h *Handler) requireAdminRoleStrict(next http.HandlerFunc) http.HandlerFunc {
    return h.withAuth(func(w http.ResponseWriter, r *http.Request) {
        claims := GetAdminClaims(r.Context())
        if claims == nil || claims.Role != "admin" {
            slog.Warn("sensitive read rejected for non-admin role", "role", func() string { if claims != nil { return claims.Role }; return "" }(), "path", r.URL.Path, "method", r.Method)
            writeError(w, http.StatusForbidden, "admin role required to read logs and cost detail")
            return
        }
        next.ServeHTTP(w, r)
    })
}

func extractBearerToken(r *http.Request) string {
    auth := r.Header.Get("Authorization")
    if strings.HasPrefix(auth, "Bearer ") {
        return strings.TrimPrefix(auth, "Bearer ")
    }
    if c, err := r.Cookie("admin_token"); err == nil && c.Value != "" {
        return c.Value
    }
    return ""
}

type createKeyRequest struct {
    Name        string      `json:"name"`
    Status      interface{} `json:"status"`
    Models      []string    `json:"models"`
    Modules     []string    `json:"modules"`
    Quota       float64     `json:"quota"`
    RPM         int         `json:"rpm"`
    TPM         int         `json:"tpm"`
    Budget      float64     `json:"budget"`
    DailyBudget float64     `json:"daily_budget"`
}

type createChannelRequest struct {
    Name      string      `json:"name"`
    Type      string      `json:"type"`
    BaseURL   string      `json:"base_url"`
    Key       string      `json:"key"`
    Models    []string    `json:"models"`
    Status    interface{} `json:"status"`
    Priority  int         `json:"priority"`
    Weight    int         `json:"weight"`
    MaxTokens int         `json:"max_tokens"`
}

func normalizeStatus(s interface{}) string {
    switch v := s.(type) {
    case float64:
        if v == 1 {
            return "active"
        }
        return "disabled"
    case string:
        return v
    default:
        return "active"
    }
}

func (h *Handler) handleKeys(w http.ResponseWriter, r *http.Request) {
    switch r.Method {
    case http.MethodGet:
        keys, err := h.store.ListKeys()
        if err != nil {
            writeError(w, http.StatusInternalServerError, "failed to list keys")
            return
        }
        result := make([]keyResponse, 0, len(keys))
        for _, k := range keys {
            result = append(result, keyResponse{
                ID:          k.Name,
                Key:         k.KeyPrefix,
                Name:        k.Name,
                Status:      statusToNumber(k.Status),
                Models:      k.AllowedModels,
                Modules:     k.ModelModules,
                Quota:       k.QuotaLimit,
                UsedQuota:   k.QuotaUsed,
                DailyBudget: k.DailyBudgetLimit,
                DailyUsed:   k.DailyUsed,
                DailyDate:   k.DailyDate,
                CreatedAt:   k.CreatedAt.Format(time.RFC3339),
            })
        }
        writeJSON(w, http.StatusOK, result)

    case http.MethodPost:
        var req createKeyRequest
        if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
            writeError(w, http.StatusBadRequest, "invalid JSON")
            return
        }
        key := store.APIKeyEntry{
            Name:             req.Name,
            Status:           normalizeStatus(req.Status),
            AllowedModels:    req.Models,
            ModelModules:     req.Modules,
            QuotaLimit:       req.Quota,
            RPM:              req.RPM,
            TPM:              req.TPM,
            BudgetLimit:      req.Budget,
            DailyBudgetLimit: req.DailyBudget,
        }
        // V1 fix: validate key fields
        if key.Name == "" {
            writeError(w, http.StatusBadRequest, "name is required")
            return
        }
        if key.QuotaLimit < 0 {
            writeError(w, http.StatusBadRequest, "quota_limit must be non-negative")
            return
        }
        if key.RPM < 0 {
            writeError(w, http.StatusBadRequest, "rpm must be non-negative")
            return
        }
        if key.TPM < 0 {
            writeError(w, http.StatusBadRequest, "tpm must be non-negative")
            return
        }
        if key.BudgetLimit < 0 {
            writeError(w, http.StatusBadRequest, "budget_limit must be non-negative")
            return
        }
        if key.DailyBudgetLimit < 0 {
            writeError(w, http.StatusBadRequest, "daily_budget_limit must be non-negative")
            return
        }
        rawKey, err := generateAPIKey()
        if err != nil {
            slog.Error("failed to generate api key", "error", err)
            writeError(w, http.StatusInternalServerError, "key generation failed")
            return
        }
        fullKey := "sk-" + rawKey
        key.KeyPrefix = "sk-" + rawKey[:8]
        key.KeyHash = hashAPIKey(fullKey)
        if err := h.store.CreateKey(&key); err != nil {
            slog.Error("failed to create key", "error", err)
            writeError(w, http.StatusConflict, "key creation failed")
            return
        }
        writeJSON(w, http.StatusCreated, map[string]interface{}{
            "name":       key.Name,
            "key_prefix": key.KeyPrefix,
            "raw_key":    fullKey,
            "status":     key.Status,
            "models":     key.AllowedModels,
            "modules":    key.ModelModules,
            "quota":      key.QuotaLimit,
            "created_at": key.CreatedAt.Format(time.RFC3339),
        })

    default:
        writeError(w, http.StatusMethodNotAllowed, "method not allowed")
    }
}

func (h *Handler) handleKeyByID(w http.ResponseWriter, r *http.Request) {
    name := strings.TrimPrefix(r.URL.Path, "/admin/api/keys/")
    if name == "" {
        writeError(w, http.StatusBadRequest, "key name required")
        return
    }

    switch r.Method {
    case http.MethodGet:
        key, err := h.store.GetKey(name)
        if err != nil {
            writeError(w, http.StatusNotFound, err.Error())
            return
        }
        // A2 (audit): never serialize the SHA-256 key hash to the admin
        // client — an offline brute-force of a low-entropy hand-written key
        // would let the attacker forge the credential. Project an explicit
        // response shape instead of the raw store entry.
        writeJSON(w, http.StatusOK, map[string]interface{}{
            "name":             key.Name,
            "key_prefix":       key.KeyPrefix,
            "status":           key.Status,
            "quota_limit":      key.QuotaLimit,
            "quota_used":       key.QuotaUsed,
            "quota_remaining":  key.QuotaRemaining,
            "allowed_models":   key.AllowedModels,
            "rpm":              key.RPM,
            "tpm":              key.TPM,
            "expires_at":       key.ExpiresAt,
            "budget_limit":     key.BudgetLimit,
            "daily_budget_limit": key.DailyBudgetLimit,
            "daily_used":       key.DailyUsed,
            "daily_date":       key.DailyDate,
            "allowed_backends": key.AllowedBackends,
            "model_modules":    key.ModelModules,
            "created_at":       key.CreatedAt.Format(time.RFC3339),
            "updated_at":       key.UpdatedAt.Format(time.RFC3339),
        })

    case http.MethodPut:
        var req createKeyRequest
        if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
            writeError(w, http.StatusBadRequest, "invalid JSON")
            return
        }
        // A2 (audit) companion fix: Update replaces the whole entry, so a PUT
        // built from the request alone used to DROP KeyHash/KeyPrefix/
        // CreatedAt — the byHash index entry was deleted and the key stopped
        // authenticating after the first edit. Load the existing entry and
        // merge: only the request-carried fields change.
        old, err := h.store.GetKey(name)
        if err != nil {
            writeError(w, http.StatusNotFound, err.Error())
            return
        }
        key := *old
        key.Status = normalizeStatus(req.Status)
        key.AllowedModels = req.Models
        key.ModelModules = req.Modules
        key.QuotaLimit = req.Quota
        key.RPM = req.RPM
        key.TPM = req.TPM
        key.BudgetLimit = req.Budget
        key.DailyBudgetLimit = req.DailyBudget
        if err := h.store.UpdateKey(&key); err != nil {
            writeError(w, http.StatusNotFound, err.Error())
            return
        }
        // e2e regression fix: the A2 projection on PUT must use the same
        // field names as GET (quota_limit etc.) — the interim hand-built map
        // used "quota"/"used_quota" and broke clients reading quota_limit.
        writeJSON(w, http.StatusOK, map[string]interface{}{
            "name":               key.Name,
            "key_prefix":         key.KeyPrefix,
            "status":             key.Status,
            "quota_limit":        key.QuotaLimit,
            "quota_used":         key.QuotaUsed,
            "quota_remaining":    key.QuotaRemaining,
            "allowed_models":     key.AllowedModels,
            "rpm":                key.RPM,
            "tpm":                key.TPM,
            "expires_at":         key.ExpiresAt,
            "budget_limit":       key.BudgetLimit,
            "daily_budget_limit": key.DailyBudgetLimit,
            "daily_used":         key.DailyUsed,
            "daily_date":         key.DailyDate,
            "allowed_backends":   key.AllowedBackends,
            "model_modules":      key.ModelModules,
            "created_at":         key.CreatedAt.Format(time.RFC3339),
            "updated_at":         key.UpdatedAt.Format(time.RFC3339),
        })

    case http.MethodDelete:
        // F8: soft-delete — revoke the key (Status=disabled) instead of
        // hard-removing it. lookupKeyByHash (middleware/auth.go) rejects any
        // non-active key, so a disabled key fails auth identically to a
        // deleted one, but the record survives for audit/quota forensics and
        // can be re-enabled. Hard delete destroyed recovery + history.
        //
        // purge=true opts into an irreversible hard delete (irreversible:
        // hash-backed record, quota history and re-enable are all gone).
        // Intended for test-residue cleanup; the UI gates it behind a typed
        // confirmation. The purge lookup happens first so an absent key 404s
        // on both paths with the same error shape.
        if r.URL.Query().Get("purge") == "true" {
            if err := h.store.DeleteKey(name); err != nil {
                slog.Error("admin: key purge failed", "key", name, "error", err)
                writeError(w, http.StatusNotFound, err.Error())
                return
            }
            slog.Info("admin: key purged (hard delete)", "key", name)
            writeJSON(w, http.StatusNoContent, nil)
            return
        }
        key, err := h.store.GetKey(name)
        if err != nil {
            writeError(w, http.StatusNotFound, err.Error())
            return
        }
        if key.Status == "disabled" {
            writeJSON(w, http.StatusNoContent, nil)
            return
        }
        key.Status = "disabled"
        if err := h.store.UpdateKey(key); err != nil {
            slog.Error("admin: soft-delete key failed", "key", name, "error", err)
            writeError(w, http.StatusInternalServerError, "failed to disable key")
            return
        }
        slog.Info("admin: key soft-deleted (disabled)", "key", name)
        writeJSON(w, http.StatusNoContent, nil)

    default:
        writeError(w, http.StatusMethodNotAllowed, "method not allowed")
    }
}

func (h *Handler) handleChannels(w http.ResponseWriter, r *http.Request) {
    switch r.Method {
    case http.MethodGet:
        channels, err := h.store.ListChannels()
        if err != nil {
            writeError(w, http.StatusInternalServerError, "failed to list channels")
            return
        }
        result := make([]channelResponse, 0, len(channels))
        for _, c := range channels {
            result = append(result, channelResponse{
                ID:        c.Name,
                Name:      c.Name,
                Type:      c.Type,
                BaseURL:   c.BaseURL,
                Models:    c.Models,
                Status:    statusToNumber(c.Status),
                Priority:  c.Priority,
                Weight:    c.Weight,
                MaxTokens: 4096,
                CreatedAt: c.CreatedAt.Format(time.RFC3339),
            })
        }
        writeJSON(w, http.StatusOK, result)

    case http.MethodPost:
        var req createChannelRequest
        if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
            writeError(w, http.StatusBadRequest, "invalid JSON")
            return
        }
        ch := store.ChannelEntry{
            Name:     req.Name,
            Type:     req.Type,
            BaseURL:  req.BaseURL,
            Models:   req.Models,
            Status:   normalizeStatus(req.Status),
            Priority: req.Priority,
            Weight:   req.Weight,
        }
        if ch.Name == "" {
            writeError(w, http.StatusBadRequest, "name is required")
            return
        }
        if err := h.store.CreateChannel(&ch); err != nil {
            writeError(w, http.StatusConflict, err.Error())
            return
        }
        writeJSON(w, http.StatusCreated, ch)

    default:
        writeError(w, http.StatusMethodNotAllowed, "method not allowed")
    }
}

func (h *Handler) handleChannelByID(w http.ResponseWriter, r *http.Request) {
    name := strings.TrimPrefix(r.URL.Path, "/admin/api/channels/")
    if name == "" {
        writeError(w, http.StatusBadRequest, "channel name required")
        return
    }

    switch r.Method {
    case http.MethodGet:
        ch, err := h.store.GetChannel(name)
        if err != nil {
            writeError(w, http.StatusNotFound, err.Error())
            return
        }
        writeJSON(w, http.StatusOK, ch)

    case http.MethodPut:
        var req createChannelRequest
        if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
            writeError(w, http.StatusBadRequest, "invalid JSON")
            return
        }
        ch := store.ChannelEntry{
            Name:     name,
            Type:     req.Type,
            BaseURL:  req.BaseURL,
            Models:   req.Models,
            Status:   normalizeStatus(req.Status),
            Priority: req.Priority,
            Weight:   req.Weight,
        }
        if err := h.store.UpdateChannel(&ch); err != nil {
            writeError(w, http.StatusNotFound, err.Error())
            return
        }
        writeJSON(w, http.StatusOK, ch)

    case http.MethodDelete:
        if err := h.store.DeleteChannel(name); err != nil {
            writeError(w, http.StatusNotFound, err.Error())
            return
        }
        writeJSON(w, http.StatusNoContent, nil)

    default:
        writeError(w, http.StatusMethodNotAllowed, "method not allowed")
    }
}

func (h *Handler) handleLogs(w http.ResponseWriter, r *http.Request) {
    if r.Method != http.MethodGet {
        writeError(w, http.StatusMethodNotAllowed, "method not allowed")
        return
    }

    filter := parseLogFilter(r)
    logs, total, err := h.store.QueryLogs(filter)
    if err != nil {
        writeError(w, http.StatusInternalServerError, "query failed")
        return
    }

    writeJSON(w, http.StatusOK, map[string]interface{}{
        "logs":  logs,
        "total": total,
        "page":  filter.Page,
        "limit": filter.PageSize,
    })
}

func (h *Handler) handleLogsFilters(w http.ResponseWriter, r *http.Request) {
    if r.Method != http.MethodGet {
        writeError(w, http.StatusMethodNotAllowed, "method not allowed")
        return
    }

    filters, err := h.store.DistinctLogFilters()
    if err != nil {
        slog.Error("distinct log filters failed", "error", err)
        writeError(w, http.StatusInternalServerError, "failed to query filters")
        return
    }

    writeJSON(w, http.StatusOK, map[string]interface{}{
        "models":   filters.Models,
        "channels": filters.Channels,
    })
}

// handleTraceQuery (#325) serves GET /admin/api/traces/{trace_id}: every
// gateway call record stamped with the X-Fusion-Trace business trace id,
// newest first. The caller reconstructs one cross-service trace (gateway +
// upstream rag/speech calls) from these rows — latency, tokens, backend,
// and error fields are all on the RequestLog record.
func (h *Handler) handleTraceQuery(w http.ResponseWriter, r *http.Request) {
    if r.Method != http.MethodGet {
        writeError(w, http.StatusMethodNotAllowed, "method not allowed")
        return
    }
    traceID := strings.TrimPrefix(r.URL.Path, "/admin/api/traces/")
    if traceID == "" || strings.Contains(traceID, "/") {
        writeError(w, http.StatusBadRequest, "missing trace id")
        return
    }

    filter := store.LogFilter{TraceID: traceID, Page: 1, PageSize: 100}
    logs, total, err := h.store.QueryLogs(filter)
    if err != nil {
        slog.Error("trace query failed", "error", err, "trace_id", traceID)
        writeError(w, http.StatusInternalServerError, "query failed")
        return
    }

    writeJSON(w, http.StatusOK, map[string]interface{}{
        "trace_id": traceID,
        "records":  logs,
        "total":    total,
    })
}

func (h *Handler) handleLogsExport(w http.ResponseWriter, r *http.Request) {
    if r.Method != http.MethodGet {
        writeError(w, http.StatusMethodNotAllowed, "method not allowed")
        return
    }

    filter := parseLogFilter(r)
    format := r.URL.Query().Get("format")
    if format == "" {
        format = "json"
    }
    if format != "json" && format != "csv" {
        writeError(w, http.StatusBadRequest, "format must be json or csv")
        return
    }

    data, err := h.store.ExportLogs(filter, format)
    if err != nil {
        writeError(w, http.StatusInternalServerError, "export failed")
        return
    }

    if format == "csv" {
        w.Header().Set("Content-Type", "text/csv")
        w.Header().Set("Content-Disposition", "attachment; filename=logs.csv")
    } else {
        w.Header().Set("Content-Type", "application/json")
        w.Header().Set("Content-Disposition", "attachment; filename=logs.json")
    }
    _, _ = w.Write(data)
}

func (h *Handler) handleAnalyticsOverview(w http.ResponseWriter, r *http.Request) {
    from, to := parseTimeRange(r)
    filter := store.LogFilter{
        Page:      1,
        PageSize:  10000,
        StartTime: &from,
        EndTime:   &to,
    }
    logs, _, err := h.store.QueryLogs(filter)
    if err != nil {
        writeError(w, http.StatusInternalServerError, "failed to query logs")
        return
    }

    var totalPrompt, totalCompletion, totalTokens int64
    var totalCost, localCost, cloudCost float64
    var totalLatencyMs float64
    var errorCount int
    modelCounts := make(map[string]int)
    errCodes := make(map[int]int)
    latencies := make([]float64, 0, len(logs))

    for _, l := range logs {
        totalPrompt += int64(l.InputTokens)
        totalCompletion += int64(l.OutputTokens)
        totalTokens += int64(l.TotalTokens)
        totalCost += l.Cost
        if l.ChannelType == "local" {
            localCost += l.Cost
        } else {
            cloudCost += l.Cost
        }
        if l.Model != "" {
            modelCounts[l.Model]++
        }
        totalLatencyMs += l.Latency
        latencies = append(latencies, l.Latency)
        if l.StatusCode >= 400 {
            errorCount++
            errCodes[l.StatusCode]++
        }
    }
    slog.Info("analytics overview computed", "samples", len(logs), "errors", errorCount)

    var avgTokens float64
    if len(logs) > 0 {
        avgTokens = float64(totalTokens) / float64(len(logs))
    }
    var avgCost float64
    if len(logs) > 0 {
        avgCost = totalCost / float64(len(logs))
    }
    var avgLatency float64
    if len(logs) > 0 {
        avgLatency = totalLatencyMs / float64(len(logs))
    }
    var errorRate float64
    if len(logs) > 0 {
        errorRate = float64(errorCount) / float64(len(logs)) * 100
    }

    modelDistribution := make([]map[string]interface{}, 0)
    for m, c := range modelCounts {
        modelDistribution = append(modelDistribution, map[string]interface{}{
            "name":  m,
            "value": c,
        })
    }

    topCodes := make([]map[string]interface{}, 0)
    for code, cnt := range errCodes {
        topCodes = append(topCodes, map[string]interface{}{
            "code":  code,
            "count": cnt,
        })
    }

    result := map[string]interface{}{
        "token": map[string]interface{}{
            "summary": map[string]interface{}{
                "total_prompt":     totalPrompt,
                "total_completion": totalCompletion,
                "total_tokens":     totalTokens,
                "avg_per_request":  int64(avgTokens),
            },
            "trend": []interface{}{},
        },
        "cost": map[string]interface{}{
            "summary": map[string]interface{}{
                "total_cost":      totalCost,
                "avg_per_request": avgCost,
                "local_cost":      localCost,
                "cloud_cost":      cloudCost,
            },
            "trend": []interface{}{},
        },
        "model": map[string]interface{}{
            "distribution": modelDistribution,
            "trend":        []interface{}{},
        },
        "latency": map[string]interface{}{
            "summary": map[string]interface{}{
                "avg_ms": avgLatency,
                "p50_ms": percentile(latencies, 50),
                "p95_ms": percentile(latencies, 95),
                "p99_ms": percentile(latencies, 99),
            },
            "trend": []interface{}{},
        },
        "error": map[string]interface{}{
            "summary": map[string]interface{}{
                "total_errors": errorCount,
                "error_rate":   errorRate,
                "top_codes":    topCodes,
            },
            "trend": []interface{}{},
        },
    }
    writeJSON(w, http.StatusOK, result)
}

// percentile returns the nearest-rank percentile of samples, or 0 when empty.
// Replaces the pre-v0.9.91 fabricated avg*1.5/avg*2 values in the analytics
// latency summary.
func percentile(samples []float64, pct float64) float64 {
    if len(samples) == 0 {
        return 0
    }
    sorted := append([]float64(nil), samples...)
    sort.Float64s(sorted)
    rank := int(float64(len(sorted))*pct/100 + 0.5)
    if rank < 1 {
        rank = 1
    }
    if rank > len(sorted) {
        rank = len(sorted)
    }
    return sorted[rank-1]
}

func (h *Handler) handleTokenStats(w http.ResponseWriter, r *http.Request) {
    from, to := parseTimeRange(r)
    groupBy := r.URL.Query().Get("group_by")
    if groupBy == "" {
        groupBy = "day"
    }
    // #6-8 fix: whitelist group_by values
    if !isValidGroupBy(groupBy) {
        writeError(w, http.StatusBadRequest, "group_by must be one of: hour, day, week, month, model, backend, key")
        return
    }
    stats, err := h.store.GetTokenStats(from, to, groupBy)
    if err != nil {
        writeError(w, http.StatusInternalServerError, "failed to get token stats")
        return
    }
    writeJSON(w, http.StatusOK, stats)
}

func (h *Handler) handleCostStats(w http.ResponseWriter, r *http.Request) {
    from, to := parseTimeRange(r)
    groupBy := r.URL.Query().Get("group_by")
    if groupBy == "" {
        groupBy = "day"
    }
    if !isValidGroupBy(groupBy) {
        writeError(w, http.StatusBadRequest, "group_by must be one of: hour, day, week, month, model, backend, key")
        return
    }
    stats, err := h.store.GetCostStats(from, to, groupBy)
    if err != nil {
        writeError(w, http.StatusInternalServerError, "failed to get cost stats")
        return
    }
    writeJSON(w, http.StatusOK, stats)
}

func (h *Handler) handleModelStats(w http.ResponseWriter, r *http.Request) {
    from, to := parseTimeRange(r)
    stats, err := h.store.GetModelStats(from, to)
    if err != nil {
        writeError(w, http.StatusInternalServerError, "failed to get model stats")
        return
    }
    writeJSON(w, http.StatusOK, stats)
}

func (h *Handler) handleLatencyStats(w http.ResponseWriter, r *http.Request) {
    from, to := parseTimeRange(r)
    stats, err := h.store.GetLatencyStats(from, to)
    if err != nil {
        writeError(w, http.StatusInternalServerError, "failed to get latency stats")
        return
    }
    writeJSON(w, http.StatusOK, stats)
}

func (h *Handler) handleErrorStats(w http.ResponseWriter, r *http.Request) {
    from, to := parseTimeRange(r)
    stats, err := h.store.GetErrorStats(from, to)
    if err != nil {
        writeError(w, http.StatusInternalServerError, "failed to get error stats")
        return
    }
    writeJSON(w, http.StatusOK, stats)
}

func (h *Handler) handleDashboard(w http.ResponseWriter, r *http.Request) {
    if r.Method != http.MethodGet {
        writeError(w, http.StatusMethodNotAllowed, "method not allowed")
        return
    }
    overview, err := h.store.GetDashboardOverview()
    if err != nil {
        writeError(w, http.StatusInternalServerError, "failed to get dashboard data")
        return
    }
    writeJSON(w, http.StatusOK, overview)
}

func (h *Handler) handleQuota(w http.ResponseWriter, r *http.Request) {
    keyName := strings.TrimPrefix(r.URL.Path, "/admin/api/quota/")
    if keyName == "" {
        writeError(w, http.StatusBadRequest, "key name required")
        return
    }

    if r.Method == http.MethodGet {
        used, limit, exceeded, err := h.store.CheckQuota(keyName)
        if err != nil {
            writeError(w, http.StatusNotFound, err.Error())
            return
        }
        writeJSON(w, http.StatusOK, map[string]interface{}{
            "key_name": keyName,
            "used":     used,
            "limit":    limit,
            "exceeded": exceeded,
        })
        return
    }

    if r.Method == http.MethodPost {
        var req struct {
            Amount float64 `json:"amount"`
        }
        if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
            writeError(w, http.StatusBadRequest, "invalid JSON")
            return
        }
        if err := h.store.DeductQuota(keyName, req.Amount); err != nil {
            writeError(w, http.StatusInternalServerError, "deduction failed")
            return
        }
        writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
        return
    }

    writeError(w, http.StatusMethodNotAllowed, "method not allowed")
}

func parseLogFilter(r *http.Request) store.LogFilter {
    q := r.URL.Query()
    filter := store.LogFilter{
        KeyName:   q.Get("key_name"),
        Model:     q.Get("model"),
        Channel:   q.Get("channel"),
        Status:    q.Get("status"),
        ProjectID: q.Get("project_id"),
        TraceID:   q.Get("trace_id"),
        Scenario:  q.Get("scenario"),
        Page:      1,
        PageSize:  50,
    }

    if p, err := strconv.Atoi(q.Get("page")); err == nil && p > 0 {
        filter.Page = p
    }
    if l, err := strconv.Atoi(q.Get("limit")); err == nil && l > 0 && l <= 500 {
        filter.PageSize = l
    }
    if mt, err := strconv.Atoi(q.Get("min_tokens")); err == nil {
        filter.MinTokens = mt
    }
    if mc, err := strconv.ParseFloat(q.Get("min_cost"), 64); err == nil {
        filter.MinCost = mc
    }

    if from := q.Get("from"); from != "" {
        if t, err := time.Parse(time.RFC3339, from); err == nil {
            filter.StartTime = &t
        }
    }
    if to := q.Get("to"); to != "" {
        if t, err := time.Parse(time.RFC3339, to); err == nil {
            filter.EndTime = &t
        }
    }

    return filter
}

func parseTimeRange(r *http.Request) (time.Time, time.Time) {
    now := time.Now()
    from := now.AddDate(0, 0, -7)
    to := now

    if f := r.URL.Query().Get("from"); f != "" {
        if t, err := time.Parse(time.RFC3339, f); err == nil {
            from = t
        }
    }
    if t := r.URL.Query().Get("to"); t != "" {
        if parsed, err := time.Parse(time.RFC3339, t); err == nil {
            to = parsed
        }
    }

    return from, to
}

func writeJSON(w http.ResponseWriter, status int, data interface{}) {
    w.Header().Set("Content-Type", "application/json")
    w.WriteHeader(status)
    if data != nil {
        _ = json.NewEncoder(w).Encode(data)
    }
}

func writeError(w http.ResponseWriter, status int, msg string) {
    w.Header().Set("Content-Type", "application/json")
    w.WriteHeader(status)
    _ = json.NewEncoder(w).Encode(map[string]interface{}{
        "error": map[string]string{
            "message": msg,
            "type":    fmt.Sprintf("http_%d", status),
        },
    })
}

// handleUsageAggregate (#326) serves GET /admin/api/usage/aggregate —
// per-(app, scenario, model) call/token/cost totals over [from, to].
// app maps to the API key name (gateway-authoritative identity), scenario
// to the X-Fusion-Scenario label; an omitted filter means "any".
func (h *Handler) handleUsageAggregate(w http.ResponseWriter, r *http.Request) {
    if r.Method != http.MethodGet {
        writeError(w, http.StatusMethodNotAllowed, "method not allowed")
        return
    }
    q := r.URL.Query()
    from, to := parseTimeRange(r)
    app := q.Get("app")
    scenario := q.Get("scenario")
    model := q.Get("model")

    rows, err := h.store.GetUsageAggregate(from, to, app, scenario, model)
    if err != nil {
        slog.Error("usage aggregate failed", "error", err)
        writeError(w, http.StatusInternalServerError, "aggregation failed")
        return
    }
    writeJSON(w, http.StatusOK, map[string]interface{}{
        "from":     from,
        "to":       to,
        "app":      app,
        "scenario": scenario,
        "model":    model,
        "rows":     rows,
        "total":    len(rows),
    })
}

// isValidGroupBy checks that group_by parameter only contains allowed values
func isValidGroupBy(val string) bool {
    switch val {
    case "hour", "day", "week", "month", "model", "backend", "key":
        return true
    default:
        return false
    }
}

func (h *Handler) handleProfitStats(w http.ResponseWriter, r *http.Request) {
    from, to := parseTimeRange(r)
    stats, err := h.store.GetKeyProfitStats(from, to)
    if err != nil {
        writeError(w, http.StatusInternalServerError, "failed to get profit stats")
        return
    }

    var totalInput, totalOutput int64
    var totalCost float64
    var totalRatio float64
    var ratioCount int
    for _, s := range stats {
        totalInput += s.TotalInput
        totalOutput += s.TotalOutput
        totalCost += s.TotalCost
        if s.Ratio > 0 {
            totalRatio += s.Ratio
            ratioCount++
        }
    }
    var avgRatio float64
    if ratioCount > 0 {
        avgRatio = totalRatio / float64(ratioCount)
    }

    writeJSON(w, http.StatusOK, map[string]interface{}{
        "keys": stats,
        "summary": map[string]interface{}{
            "total_keys":      len(stats),
            "avg_ratio":       avgRatio,
            "total_input":     totalInput,
            "total_output":    totalOutput,
            "total_cost":      totalCost,
        },
    })
}

// Frontend response adapters — map backend fields to frontend-expected names

type keyResponse struct {
    ID          string   `json:"id"`
    Key         string   `json:"key"`
    Name        string   `json:"name"`
    Status      int      `json:"status"`
    Models      []string `json:"models"`
    Modules     []string `json:"modules"`
    Quota       float64  `json:"quota"`
    UsedQuota   float64  `json:"used_quota"`
    DailyBudget float64  `json:"daily_budget"`
    DailyUsed   float64  `json:"daily_used"`
    DailyDate   string   `json:"daily_date"`
    CreatedAt   string   `json:"created_at"`
}

type channelResponse struct {
    ID        string   `json:"id"`
    Name      string   `json:"name"`
    Type      string   `json:"type"`
    BaseURL   string   `json:"base_url"`
    Models    []string `json:"models"`
    Status    int      `json:"status"`
    Priority  int      `json:"priority"`
    Weight    int      `json:"weight"`
    MaxTokens int      `json:"max_tokens"`
    CreatedAt string   `json:"created_at"`
}

func statusToNumber(s string) int {
    if s == "active" || s == "enabled" {
        return 1
    }
    return 0
}

type ratioTierRuleResponse struct {
    MaxRatio float64 `json:"max_ratio"`
    Backend  string  `json:"backend"`
}

type tokenTierRuleResponse struct {
    MaxTokens int    `json:"max_tokens"`
    Backend   string `json:"backend"`
}

type routingConfigResponse struct {
    Mode                      string                   `json:"mode"`
    DefaultModel              string                   `json:"default_model"`
    CloudModels               []string                 `json:"cloud_models"`
    TokenThreshold            int                      `json:"token_threshold"`
    OutputInputRatioThreshold float64                  `json:"output_input_ratio_threshold"`
    RatioTiersEnabled         bool                     `json:"ratio_tiers_enabled"`
    RatioTiersRules           []ratioTierRuleResponse  `json:"ratio_tiers_rules"`
    TokenTiersEnabled         bool                     `json:"token_tiers_enabled"`
    TokenTiersMetric          string                   `json:"token_tiers_metric"`
    TokenTiersRules           []tokenTierRuleResponse  `json:"token_tiers_rules"`
    LocalPriorityEnabled      bool                     `json:"local_priority_enabled"`
    MaxSystemMemoryRatio      float64                  `json:"max_system_memory_ratio"`
    MaxMLXMemoryRatio         float64                  `json:"max_mlx_memory_ratio"`
    MaxConcurrent             int                      `json:"max_concurrent"`
    CircuitBreakerEnabled     bool                     `json:"circuit_breaker_enabled"`
    FallbackEnabled           bool                     `json:"fallback_enabled"`
    FallbackCloudDefault      string                   `json:"fallback_cloud_default"`
}

type routingConfigUpdate struct {
    Mode                      *string                   `json:"mode,omitempty"`
    DefaultModel              *string                   `json:"default_model,omitempty"`
    CloudModels               *[]string                 `json:"cloud_models,omitempty"`
    TokenThreshold            *int                      `json:"token_threshold,omitempty"`
    OutputInputRatioThreshold *float64                  `json:"output_input_ratio_threshold,omitempty"`
    RatioTiersEnabled         *bool                     `json:"ratio_tiers_enabled,omitempty"`
    RatioTiersRules           *[]ratioTierRuleResponse  `json:"ratio_tiers_rules,omitempty"`
    TokenTiersEnabled         *bool                     `json:"token_tiers_enabled,omitempty"`
    TokenTiersMetric          *string                   `json:"token_tiers_metric,omitempty"`
    TokenTiersRules           *[]tokenTierRuleResponse  `json:"token_tiers_rules,omitempty"`
    LocalPriorityEnabled      *bool                     `json:"local_priority_enabled,omitempty"`
    MaxSystemMemoryRatio      *float64                  `json:"max_system_memory_ratio,omitempty"`
    MaxMLXMemoryRatio         *float64                  `json:"max_mlx_memory_ratio,omitempty"`
    MaxConcurrent             *int                      `json:"max_concurrent,omitempty"`
    CircuitBreakerEnabled     *bool                     `json:"circuit_breaker_enabled,omitempty"`
    FallbackEnabled           *bool                     `json:"fallback_enabled,omitempty"`
    FallbackCloudDefault      *string                   `json:"fallback_cloud_default,omitempty"`
}

func (h *Handler) handleRoutingConfig(w http.ResponseWriter, r *http.Request) {
    switch r.Method {
    case http.MethodGet:
        h.handleGetRoutingConfig(w, r)
    case http.MethodPut:
        h.handleUpdateRoutingConfig(w, r)
    default:
        writeError(w, http.StatusMethodNotAllowed, "method not allowed")
    }
}

func (h *Handler) handleGetRoutingConfig(w http.ResponseWriter, r *http.Request) {
    snap := config.GetSnapshot()
    cfg := &snap.Config
    ratioRules := make([]ratioTierRuleResponse, 0, len(cfg.Routing.RatioTiers.Rules))
    for _, r := range cfg.Routing.RatioTiers.Rules {
        ratioRules = append(ratioRules, ratioTierRuleResponse{MaxRatio: r.MaxRatio, Backend: r.Backend})
    }
    tokenRules := make([]tokenTierRuleResponse, 0, len(cfg.Routing.TokenTiers.Rules))
    for _, r := range cfg.Routing.TokenTiers.Rules {
        tokenRules = append(tokenRules, tokenTierRuleResponse{MaxTokens: r.MaxTokens, Backend: r.Backend})
    }
    resp := routingConfigResponse{
        Mode:                      cfg.Routing.Mode,
        DefaultModel:              cfg.Routing.DefaultModel,
        CloudModels:               cfg.Routing.CloudModels,
        TokenThreshold:            cfg.Routing.TokenThreshold,
        OutputInputRatioThreshold: cfg.Routing.OutputInputRatioThreshold,
        RatioTiersEnabled:         cfg.Routing.RatioTiers.Enabled,
        RatioTiersRules:           ratioRules,
        TokenTiersEnabled:         cfg.Routing.TokenTiers.Enabled,
        TokenTiersMetric:          cfg.Routing.TokenTiers.Metric,
        TokenTiersRules:           tokenRules,
        LocalPriorityEnabled:      cfg.Routing.LocalPriority.Enabled,
        MaxSystemMemoryRatio:      cfg.Routing.LocalPriority.MaxSystemMemoryRatio,
        MaxMLXMemoryRatio:         cfg.Routing.LocalPriority.MaxMLXMemoryRatio,
        MaxConcurrent:             cfg.Routing.LocalPriority.MaxConcurrent,
        CircuitBreakerEnabled:     cfg.Routing.CircuitBreaker.FailureThreshold > 0,
        FallbackEnabled:           cfg.Routing.Fallback.Enabled,
        FallbackCloudDefault:      cfg.Routing.Fallback.CloudDefault,
    }
    slog.Info("routing config read", "token_threshold", resp.TokenThreshold, "ratio_threshold", resp.OutputInputRatioThreshold,
        "ratio_tiers_enabled", resp.RatioTiersEnabled, "ratio_tiers_rules", len(resp.RatioTiersRules))
    writeJSON(w, http.StatusOK, resp)
}

func (h *Handler) handleUpdateRoutingConfig(w http.ResponseWriter, r *http.Request) {
    var req routingConfigUpdate
    if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
        writeError(w, http.StatusBadRequest, "invalid request body")
        return
    }

    if h.configPath == "" {
        writeError(w, http.StatusInternalServerError, "config file path not configured")
        return
    }

    h.configMutex.Lock()
    defer h.configMutex.Unlock()

    raw, err := os.ReadFile(h.configPath)
    if err != nil {
        slog.Error("failed to read config file", "path", h.configPath, "error", err)
        writeError(w, http.StatusInternalServerError, "failed to read config file")
        return
    }

    var doc map[string]interface{}
    if err := yaml.Unmarshal(raw, &doc); err != nil {
        slog.Error("failed to parse config yaml", "error", err)
        writeError(w, http.StatusInternalServerError, "failed to parse config file")
        return
    }

    routing, _ := doc["routing"].(map[string]interface{})
    if routing == nil {
        routing = make(map[string]interface{})
        doc["routing"] = routing
    }

    if req.TokenThreshold != nil {
        routing["token_threshold"] = *req.TokenThreshold
    }
    if req.Mode != nil {
        if *req.Mode != "local" && *req.Mode != "cloud" && *req.Mode != "hybrid" {
            writeError(w, http.StatusBadRequest, "mode must be local, cloud, or hybrid")
            return
        }
        routing["mode"] = *req.Mode
    }
    if req.DefaultModel != nil {
        routing["default_model"] = *req.DefaultModel
    }
    if req.CloudModels != nil {
        routing["cloud_models"] = *req.CloudModels
    }
    if req.OutputInputRatioThreshold != nil {
        routing["output_input_ratio_threshold"] = *req.OutputInputRatioThreshold
    }
    if req.LocalPriorityEnabled != nil || req.MaxSystemMemoryRatio != nil ||
        req.MaxMLXMemoryRatio != nil || req.MaxConcurrent != nil {
        lp, _ := routing["local_priority"].(map[string]interface{})
        if lp == nil {
            lp = make(map[string]interface{})
            routing["local_priority"] = lp
        }
        if req.LocalPriorityEnabled != nil {
            lp["enabled"] = *req.LocalPriorityEnabled
        }
        if req.MaxSystemMemoryRatio != nil {
            lp["max_system_memory_ratio"] = *req.MaxSystemMemoryRatio
        }
        if req.MaxMLXMemoryRatio != nil {
            lp["max_mlx_memory_ratio"] = *req.MaxMLXMemoryRatio
        }
        if req.MaxConcurrent != nil {
            lp["max_concurrent"] = *req.MaxConcurrent
        }
    }
    if req.CircuitBreakerEnabled != nil {
        cb, _ := routing["circuit_breaker"].(map[string]interface{})
        if cb == nil {
            cb = make(map[string]interface{})
            routing["circuit_breaker"] = cb
        }
        snap := config.GetSnapshot()
        if *req.CircuitBreakerEnabled {
            cb["failure_threshold"] = snap.Config.Routing.CircuitBreaker.FailureThreshold
            if snap.Config.Routing.CircuitBreaker.FailureThreshold == 0 {
                cb["failure_threshold"] = 5
            }
        } else {
            cb["failure_threshold"] = 0
        }
    }
    if req.FallbackEnabled != nil || req.FallbackCloudDefault != nil {
        fb, _ := routing["fallback"].(map[string]interface{})
        if fb == nil {
            fb = make(map[string]interface{})
            routing["fallback"] = fb
        }
        if req.FallbackEnabled != nil {
            fb["enabled"] = *req.FallbackEnabled
        }
        if req.FallbackCloudDefault != nil {
            fb["cloud_default"] = *req.FallbackCloudDefault
        }
    }
    if req.RatioTiersEnabled != nil || req.RatioTiersRules != nil {
        rt, _ := routing["ratio_tiers"].(map[string]interface{})
        if rt == nil {
            rt = make(map[string]interface{})
            routing["ratio_tiers"] = rt
        }
        if req.RatioTiersEnabled != nil {
            rt["enabled"] = *req.RatioTiersEnabled
        }
        if req.RatioTiersRules != nil {
            var yamlRules []interface{}
            for _, rule := range *req.RatioTiersRules {
                yamlRules = append(yamlRules, map[string]interface{}{
                    "max_ratio": rule.MaxRatio,
                    "backend":   rule.Backend,
                })
            }
            rt["rules"] = yamlRules
        }
    }
    if req.TokenTiersEnabled != nil || req.TokenTiersMetric != nil || req.TokenTiersRules != nil {
        tt, _ := routing["token_tiers"].(map[string]interface{})
        if tt == nil {
            tt = make(map[string]interface{})
            routing["token_tiers"] = tt
        }
        if req.TokenTiersEnabled != nil {
            tt["enabled"] = *req.TokenTiersEnabled
        }
        if req.TokenTiersMetric != nil {
            tt["metric"] = *req.TokenTiersMetric
        }
        if req.TokenTiersRules != nil {
            var yamlRules []interface{}
            for _, rule := range *req.TokenTiersRules {
                yamlRules = append(yamlRules, map[string]interface{}{
                    "max_tokens": rule.MaxTokens,
                    "backend":    rule.Backend,
                })
            }
            tt["rules"] = yamlRules
        }
    }

    // B13 (audit): atomic write + pre-write validation + explicit reload —
    // same EI1 semantics as updateYAMLSection. The raw write could race a
    // concurrent Reload into a truncated read, and without the reload the
    // live snapshot stayed stale until an unrelated PUT.
    if err := validateAndWriteYAML(h.configPath, doc); err != nil {
        slog.Error("failed to write config file", "path", h.configPath, "error", err)
        writeError(w, http.StatusInternalServerError, "failed to write config file")
        return
    }

    if _, err := config.Reload(h.configPath); err != nil {
        slog.Error("config file written but reload failed — live snapshot is STALE",
            "path", h.configPath, "error", err)
        writeError(w, http.StatusInternalServerError, "config written but reload failed, live config stale")
        return
    }

    slog.Info("routing config updated via admin API", "path", h.configPath)
    h.handleGetRoutingConfig(w, r)
}

type backendResponse struct {
    Name    string   `json:"name"`
    Type    string   `json:"type"`
    BaseURL string   `json:"base_url"`
    APIKey  string   `json:"api_key"`
    Timeout string   `json:"timeout"`
    Enabled bool     `json:"enabled"`
    Models  []string `json:"models"`
}

type backendUpdateRequest struct {
    BaseURL *string   `json:"base_url,omitempty"`
    APIKey  *string   `json:"api_key,omitempty"`
    Enabled *bool     `json:"enabled,omitempty"`
    Timeout *string   `json:"timeout,omitempty"`
    Models  *[]string `json:"models,omitempty"`
}

type backendCreateRequest struct {
    Name      string   `json:"name"`
    Type      string   `json:"type"`
    BaseURL   string   `json:"base_url"`
    APIKey    string   `json:"api_key"`
    APIKeyEnv string   `json:"api_key_env"`
    Timeout   string   `json:"timeout"`
    Models    []string `json:"models"`
    Enabled   *bool    `json:"enabled"`
}

var backendNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)

func validateBackendBaseURL(raw string) error {
    if strings.TrimSpace(raw) == "" {
        return nil
    }
    parsed, err := url.Parse(raw)
    if err != nil {
        return fmt.Errorf("base_url is not a valid URL")
    }
    if parsed.Scheme != "http" && parsed.Scheme != "https" {
        return fmt.Errorf("base_url must start with http:// or https://")
    }
    if parsed.Host == "" {
        return fmt.Errorf("base_url must include a host")
    }
    return nil
}

func normalizeBackendModels(models []string) []string {
    out := make([]string, 0, len(models))
    seen := make(map[string]struct{}, len(models))
    for _, m := range models {
        m = strings.TrimSpace(m)
        if m == "" {
            continue
        }
        if _, ok := seen[m]; ok {
            continue
        }
        seen[m] = struct{}{}
        out = append(out, m)
    }
    return out
}

func (h *Handler) createBackend(w http.ResponseWriter, r *http.Request) {
    var req backendCreateRequest
    if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
        writeError(w, http.StatusBadRequest, "invalid request body")
        return
    }
    req.Name = strings.TrimSpace(req.Name)
    req.Type = strings.TrimSpace(req.Type)
    if !backendNamePattern.MatchString(req.Name) {
        writeError(w, http.StatusBadRequest, "name must be 1-64 chars: letters, digits, dot, dash, underscore")
        return
    }
    if req.Type == "" {
        writeError(w, http.StatusBadRequest, "type is required")
        return
    }
    if _, err := adapter.LookupProviderFactory(req.Type); err != nil {
        writeError(w, http.StatusBadRequest, "unsupported backend type: "+req.Type)
        return
    }
    if err := validateBackendBaseURL(req.BaseURL); err != nil {
        writeError(w, http.StatusBadRequest, err.Error())
        return
    }
    if req.Timeout != "" {
        d, err := time.ParseDuration(req.Timeout)
        if err != nil || d <= 0 {
            writeError(w, http.StatusBadRequest, "timeout must be a positive duration such as 60s")
            return
        }
    }
    if strings.TrimSpace(req.APIKey) != "" && strings.TrimSpace(req.APIKeyEnv) != "" {
        writeError(w, http.StatusBadRequest, "provide api_key or api_key_env, not both")
        return
    }
    if h.configPath == "" {
        writeError(w, http.StatusInternalServerError, "config file path not configured")
        return
    }

    h.configMutex.Lock()
    defer h.configMutex.Unlock()

    doc, err := readYAMLDoc(h.configPath)
    if err != nil {
        slog.Error("failed to read config file", "path", h.configPath, "error", err)
        writeError(w, http.StatusInternalServerError, "failed to read config file")
        return
    }
    backends := getOrCreateSection(doc, "backends")
    if _, exists := backends[req.Name]; exists {
        writeError(w, http.StatusConflict, "backend already exists: "+req.Name)
        return
    }

    enabled := true
    if req.Enabled != nil {
        enabled = *req.Enabled
    }
    entry := map[string]interface{}{
        "type":    req.Type,
        "enabled": enabled,
    }
    if strings.TrimSpace(req.BaseURL) != "" {
        entry["base_url"] = strings.TrimSpace(req.BaseURL)
    }
    if strings.TrimSpace(req.APIKey) != "" {
        entry["api_key"] = strings.TrimSpace(req.APIKey)
    }
    if strings.TrimSpace(req.APIKeyEnv) != "" {
        entry["api_key_env"] = strings.TrimSpace(req.APIKeyEnv)
    }
    if req.Timeout != "" {
        entry["timeout"] = req.Timeout
    }
    if models := normalizeBackendModels(req.Models); len(models) > 0 {
        entry["models"] = models
    }
    backends[req.Name] = entry

    if err := validateAndWriteYAML(h.configPath, doc); err != nil {
        slog.Error("failed to write config file", "path", h.configPath, "error", err)
        writeError(w, http.StatusBadRequest, "config rejected: "+err.Error())
        return
    }
    if _, err := config.Reload(h.configPath); err != nil {
        slog.Error("config file written but reload failed — live snapshot is STALE",
            "path", h.configPath, "error", err)
        writeError(w, http.StatusInternalServerError, "config written but reload failed, live config stale")
        return
    }

    slog.Info("backend created via admin API", "backend", req.Name, "type", req.Type)
    b := config.GetSnapshot().Config.Backends[req.Name]
    writeJSON(w, http.StatusCreated, backendResponse{
        Name:    req.Name,
        Type:    b.Type,
        BaseURL: b.BaseURL,
        APIKey:  maskAPIKey(b.APIKey),
        Timeout: b.Timeout.String(),
        Enabled: b.Enabled,
    })
}

func (h *Handler) deleteBackend(w http.ResponseWriter, r *http.Request, name string) {
    if h.configPath == "" {
        writeError(w, http.StatusInternalServerError, "config file path not configured")
        return
    }
    snap := config.GetSnapshot()
    target, ok := snap.Config.Backends[name]
    if !ok {
        writeError(w, http.StatusNotFound, "backend not found")
        return
    }
    if target.Enabled {
        enabledOthers := 0
        for other, b := range snap.Config.Backends {
            if other != name && b.Enabled {
                enabledOthers++
            }
        }
        if enabledOthers == 0 {
            writeError(w, http.StatusConflict, "cannot delete the last enabled backend")
            return
        }
    }

    h.configMutex.Lock()
    defer h.configMutex.Unlock()

    doc, err := readYAMLDoc(h.configPath)
    if err != nil {
        slog.Error("failed to read config file", "path", h.configPath, "error", err)
        writeError(w, http.StatusInternalServerError, "failed to read config file")
        return
    }
    backends, _ := doc["backends"].(map[string]interface{})
    if backends == nil {
        writeError(w, http.StatusInternalServerError, "backends section not found in config")
        return
    }
    if _, exists := backends[name]; !exists {
        writeError(w, http.StatusNotFound, "backend not found in config file")
        return
    }
    delete(backends, name)

    if err := validateAndWriteYAML(h.configPath, doc); err != nil {
        slog.Error("failed to write config file", "path", h.configPath, "error", err)
        writeError(w, http.StatusBadRequest, "config rejected: "+err.Error())
        return
    }
    if _, err := config.Reload(h.configPath); err != nil {
        slog.Error("config file written but reload failed — live snapshot is STALE",
            "path", h.configPath, "error", err)
        writeError(w, http.StatusInternalServerError, "config written but reload failed, live config stale")
        return
    }

    slog.Info("backend deleted via admin API", "backend", name)
    writeJSON(w, http.StatusOK, map[string]string{"deleted": name})
}

func maskAPIKey(key string) string {
    if key == "" {
        return ""
    }
    if len(key) <= 4 {
        return "****"
    }
    return "****" + key[len(key)-4:]
}

func (h *Handler) handleBackendsConfig(w http.ResponseWriter, r *http.Request) {
    if r.Method == http.MethodPost {
        h.createBackend(w, r)
        return
    }
    if r.Method != http.MethodGet {
        writeError(w, http.StatusMethodNotAllowed, "method not allowed")
        return
    }
    snap := config.GetSnapshot()
    result := make([]backendResponse, 0)
    for name, b := range snap.Config.Backends {
        result = append(result, backendResponse{
            Name:    name,
            Type:    b.Type,
            BaseURL: b.BaseURL,
            APIKey:  maskAPIKey(b.APIKey),
            Timeout: b.Timeout.String(),
            Enabled: b.Enabled,
            Models:  b.Models,
        })
    }
    slog.Info("backends config read", "count", len(result))
    writeJSON(w, http.StatusOK, result)
}

func (h *Handler) handleBackendByName(w http.ResponseWriter, r *http.Request) {
    name := strings.TrimPrefix(r.URL.Path, "/admin/api/config/backends/")
    if name == "" {
        writeError(w, http.StatusBadRequest, "backend name required")
        return
    }

    switch r.Method {
    case http.MethodGet:
        snap := config.GetSnapshot()
        b, ok := snap.Config.Backends[name]
        if !ok {
            writeError(w, http.StatusNotFound, "backend not found")
            return
        }
        writeJSON(w, http.StatusOK, backendResponse{
            Name:    name,
            Type:    b.Type,
            BaseURL: b.BaseURL,
            APIKey:  maskAPIKey(b.APIKey),
            Timeout: b.Timeout.String(),
            Enabled: b.Enabled,
            Models:  b.Models,
        })

    case http.MethodPut:
        var req backendUpdateRequest
        if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
            writeError(w, http.StatusBadRequest, "invalid request body")
            return
        }

        if h.configPath == "" {
            writeError(w, http.StatusInternalServerError, "config file path not configured")
            return
        }

        snap := config.GetSnapshot()
        if _, ok := snap.Config.Backends[name]; !ok {
            writeError(w, http.StatusNotFound, "backend not found")
            return
        }

        h.configMutex.Lock()
        defer h.configMutex.Unlock()

        raw, err := os.ReadFile(h.configPath)
        if err != nil {
            slog.Error("failed to read config file", "path", h.configPath, "error", err)
            writeError(w, http.StatusInternalServerError, "failed to read config file")
            return
        }

        var doc map[string]interface{}
        if err := yaml.Unmarshal(raw, &doc); err != nil {
            slog.Error("failed to parse config yaml", "error", err)
            writeError(w, http.StatusInternalServerError, "failed to parse config file")
            return
        }

        backends, _ := doc["backends"].(map[string]interface{})
        if backends == nil {
            writeError(w, http.StatusInternalServerError, "backends section not found in config")
            return
        }

        backend, _ := backends[name].(map[string]interface{})
        if backend == nil {
            writeError(w, http.StatusNotFound, "backend not found in config file")
            return
        }

        if req.BaseURL != nil {
            backend["base_url"] = *req.BaseURL
        }
        // B13 (audit): the frontend echoes the masked api_key ("****xxxx")
        // from GET back on PUT — writing it verbatim destroyed the real
        // upstream credential. applyMaskedString skips empty/masked values.
        applyMaskedString(backend, "api_key", req.APIKey)
        if req.Enabled != nil {
            backend["enabled"] = *req.Enabled
        }
        if req.Timeout != nil {
            backend["timeout"] = *req.Timeout
        }
        if req.Models != nil {
            backend["models"] = normalizeBackendModels(*req.Models)
        }

        // B13 (audit): atomic write + pre-write validation + explicit reload,
        // same as routing PUT.
        if err := validateAndWriteYAML(h.configPath, doc); err != nil {
            slog.Error("failed to write config file", "path", h.configPath, "error", err)
            writeError(w, http.StatusInternalServerError, "failed to write config file")
            return
        }

        if _, err := config.Reload(h.configPath); err != nil {
            slog.Error("config file written but reload failed — live snapshot is STALE",
                "path", h.configPath, "error", err)
            writeError(w, http.StatusInternalServerError, "config written but reload failed, live config stale")
            return
        }

        slog.Info("backend config updated via admin API", "backend", name, "path", h.configPath)

        newSnap := config.GetSnapshot()
        b := newSnap.Config.Backends[name]
        writeJSON(w, http.StatusOK, backendResponse{
            Name:    name,
            Type:    b.Type,
            BaseURL: b.BaseURL,
            APIKey:  maskAPIKey(b.APIKey),
            Timeout: b.Timeout.String(),
            Enabled: b.Enabled,
            Models:  b.Models,
        })

    case http.MethodDelete:
        h.deleteBackend(w, r, name)

    default:
        writeError(w, http.StatusMethodNotAllowed, "method not allowed")
    }
}

func generateAPIKey() (string, error) {
    b := make([]byte, 24)
    if _, err := rand.Read(b); err != nil {
        return "", err
    }
    return hex.EncodeToString(b), nil
}

func hashAPIKey(key string) string {
    sum := sha256.Sum256([]byte(key))
    return hex.EncodeToString(sum[:])
}
