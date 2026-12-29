package middleware

// #514: try-quota gate middleware. Runs LAST in the chain (after auth/RBAC/
// budget/rate-limit). When try_quota.enabled, every product LLM call must
// carry a valid fusion-identity HS256 access token in the
// X-Fusion-Identity-Token header;
// the metering key is the token's `sub`. Pre-check: used_today(sub) +
// tokenizer estimate vs the user's daily budget → 429 over budget. The sub
// + estimate are stamped onto the request-log entry so the finalize path
// (outer withMiddleware defer, same entry-pointer pattern as
// StampAPIKeyName) can account real usage without any ctx-propagation trap.

import (
    "bytes"
    "crypto/hmac"
    "crypto/sha256"
    "encoding/hex"
    "encoding/json"
    "fmt"
    "log/slog"
    "net/http"
    "strings"
    "sync"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/httpx"
    "github.com/fusion-gateway/fusion-gateway/internal/safego"
    "github.com/fusion-gateway/fusion-gateway/internal/store"
    "github.com/fusion-gateway/fusion-gateway/internal/tryquota"
)

// TryQuotaSettings is one resolved snapshot of the try_quota config (hot-
// reload safe — read fresh per request).
type TryQuotaSettings struct {
    // Enabled gates the whole meter.
    Enabled bool
    // Budget is the default per-user daily token budget.
    Budget int
    // Algorithm is the configured jwt_algorithm ("rs256"/"hs256"; empty =
    // resolve by provisioning — see resolveAlgorithm).
    Algorithm string
    // Secret is the HS256 shared secret (hs256 mode).
    Secret string
    // IdentityURL is the fusion-identity base URL for JWKS discovery
    // (rs256 mode).
    IdentityURL string
    // EstimateFallback is the estimate floor when the body is unreadable.
    EstimateFallback int
    // ResetWindow (G3): "daily" (default) / "weekly" / "monthly" — the
    // bucket the budget applies to. Forwarded to the store.
    ResetWindow string
    // SoftLimitPercent (G3): 0 (default) = off; otherwise when a request
    // pushes projected usage to this percent of the budget, fire the
    // soft-limit alert (log + webhook) once per window.
    SoftLimitPercent int
    // AlertWebhook (G3): POST target for the soft-limit alert JSON. Empty =
    // log-only alerting (webhook is an addition, never a dependency).
    AlertWebhook string
    // EmitEvent (governance dashboard): optional structured-event sink for
    // the fg_gateway_events stream (wired from the server's persistence
    // sink). Nil = log-only; never gates the request.
    EmitEvent func(level, event string, detail map[string]any)
    // GuestSecret is the HMAC shared secret held by trusted server-side
    // callers (#999, fusion-site funnel). Empty = the guest plane is off and
    // guest credentials are rejected like any other anonymous call.
    GuestSecret string
    // GuestBudget is the daily token budget for `anon:<uuid>` subs. 0 =
    // anon subs fall back to the global Budget.
    GuestBudget int
    // SubBudgets is the static per-sub budget map (config: try_quota
    // sub_budgets). Resolved below admin overrides, above guest/global.
    SubBudgets map[string]int
}

// EffectiveBudget resolves the per-sub daily budget (#999): admin override >
// static sub_budgets entry > anon guest budget > global default. Zero-valued
// entries are skipped (they mean "unset", not "free"). SubB budgets never
// apply to non-anon subs through the guest path — a guest sub is always
// `anon:<uuid>`, so identity users can never be silently downgraded by a
// guest-budget entry.
func (s TryQuotaSettings) EffectiveBudget(sub string, override int, hasOverride bool) int {
    if hasOverride && override > 0 {
        return override
    }
    if b, ok := s.SubBudgets[sub]; ok && b > 0 {
        return b
    }
    if strings.HasPrefix(sub, "anon:") && s.GuestBudget > 0 {
        return s.GuestBudget
    }
    return s.Budget
}

// TryQuotaConfigSource resolves the current try_quota config (hot-reload
// safe — reads the snapshot, never a stale copy).
type TryQuotaConfigSource func() TryQuotaSettings

// tryQuotaDefaultIdentityURL matches the #517 shell-SSO fallback port.
const tryQuotaDefaultIdentityURL = "http://127.0.0.1:11470"

// resolveAlgorithm maps the configured jwt_algorithm to a verifier mode.
// Empty resolves by provisioning: rs256 when jwt_secret is empty (the
// deployed fusion-identity signs RS256 against its JWKS), hs256 when a
// shared secret is set (test/local profile). An explicit value always wins;
// an unknown value returns "" (caller warns + passes through).
func resolveAlgorithm(s TryQuotaSettings) string {
    switch strings.ToLower(strings.TrimSpace(s.Algorithm)) {
    case "rs256":
        return "rs256"
    case "hs256":
        return "hs256"
    case "":
        if s.Secret != "" {
            return "hs256"
        }
        return "rs256"
    default:
        return ""
    }
}

// tryQuotaJWKSURL derives the JWKS discovery URL from the identity base URL.
func tryQuotaJWKSURL(identityURL string) string {
    base := strings.TrimSpace(identityURL)
    if base == "" {
        base = tryQuotaDefaultIdentityURL
    }
    return strings.TrimSuffix(base, "/") + "/.well-known/jwks.json"
}

// exactGatePaths are the single-endpoint LLM routes; prefixGatePaths cover
// sub-path families (/v1/audio/transcriptions, /v1/audio/translations, ...).
var (
    exactGatePaths  = []string{"/v1/chat/completions", "/v1/completions", "/v1/embeddings", "/v1/messages", "/v1/rerank"}
    prefixGatePaths = []string{"/v1/images/", "/v1/audio/"}
)

// gateApplies scopes the gate to product LLM call paths only. The gate must
// NOT run on admin/ops surfaces: /admin/api/* requests authenticate with the
// admin JWT and carry no identity token — gating them made every admin
// endpoint 401 the moment try_quota.enabled flipped on (caught in live
// verification). /v1/models and other discovery routes stay ungated too —
// the quota is a usage limit, not an access wall for metadata.
func gateApplies(path string) bool {
    for _, p := range exactGatePaths {
        if path == p {
            return true
        }
    }
    for _, p := range prefixGatePaths {
        if strings.HasPrefix(path, p) {
            return true
        }
    }
    return false
}

// TryQuota builds the gate middleware. store may be nil (metering disabled
// server-side; the gate itself still runs when enabled). The verifier is
// built lazily from the resolved algorithm and rebuilt only when the config
// inputs change (hot-reload safe).
func TryQuota(cfgSrc TryQuotaConfigSource, meter *tryquota.Store, estimate func(r *http.Request) int) func(http.Handler) http.Handler {
    var mu sync.Mutex
    var verifier tryquota.Verifier
    var builtAlg, builtSecret, builtURL string
    buildVerifier := func(s TryQuotaSettings) (tryquota.Verifier, error) {
        mu.Lock()
        defer mu.Unlock()
        alg := resolveAlgorithm(s)
        if verifier != nil && alg == builtAlg && s.Secret == builtSecret && s.IdentityURL == builtURL {
            return verifier, nil
        }
        switch alg {
        case "hs256":
            verifier = tryquota.NewHS256Verifier(s.Secret)
        case "rs256":
            verifier = tryquota.NewRS256Verifier(tryQuotaJWKSURL(s.IdentityURL))
        default:
            return nil, fmt.Errorf("invalid try_quota.jwt_algorithm %q", s.Algorithm)
        }
        builtAlg, builtSecret, builtURL = alg, s.Secret, s.IdentityURL
        slog.Info("try-quota: verifier built", "algorithm", alg)
        return verifier, nil
    }
    return func(next http.Handler) http.Handler {
        return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
            if !gateApplies(r.URL.Path) {
                next.ServeHTTP(w, r)
                return
            }
            settings := cfgSrc()
            budget := settings.Budget
            estFallback := settings.EstimateFallback
            if !settings.Enabled {
                next.ServeHTTP(w, r)
                return
            }
            // hs256 without a shared secret = not provisioned: pass through
            // (unchanged #514 behavior).
            if resolveAlgorithm(settings) == "hs256" && settings.Secret == "" {
                next.ServeHTTP(w, r)
                return
            }
            verifier, err := buildVerifier(settings)
            if err != nil {
                slog.Warn("try-quota: verifier unavailable, gate passes through", "error", err)
                next.ServeHTTP(w, r)
                return
            }
            // #619 live-verify: a server booted without try_quota has a nil
            // meter (the store used to be built at boot only when enabled).
            // Hot-reload enabling the gate must degrade to a logged
            // pass-through, never a nil-receiver panic on every gated call.
            if meter == nil {
                slog.Warn("try-quota: gate enabled but no meter store built (try_quota was absent at boot), passing through unmetered — restart or boot with try_quota to meter")
                next.ServeHTTP(w, r)
                return
            }
            // Admin/master-key principals are operational traffic, not
            // product users — never metered, never gated.
            if IsMasterKey(r.Context()) {
                next.ServeHTTP(w, r)
                return
            }
            token := identityToken(r)
            // gateway#779: a PAT principal meters under its identity sub —
            // the same ledger every website surface shares. Whitelist users
            // skip the gate entirely (they hold unlimited quota).
            var patIdent *PATIdentity
            if p := PrincipalFromContext(r.Context()); p != nil && p.PAT != nil {
                if p.PAT.Unlimited {
                    slog.Debug("try-quota: whitelist user, gate skipped", "sub", p.PAT.Sub)
                    next.ServeHTTP(w, r)
                    return
                }
                patIdent = p.PAT
            }
            var sub string
            if patIdent != nil {
                sub = patIdent.Sub
            } else if token == "" {
                // #999: guest credentials (HMAC-signed by a trusted
                // server-side caller) meter the anonymous funnel. Presenting
                // either header opts into the guest contract: both must
                // verify or the request is rejected — a present-but-invalid
                // guest credential never falls through to a different
                // rejection path.
                if gk, gs := guestCredentials(r); gk != "" || gs != "" {
                    gsub, ok := verifyGuestKey(gk, gs, settings.GuestSecret)
                    if !ok {
                        slog.Info("try-quota: guest credentials rejected", "key_present", gk != "", "sig_present", gs != "")
                        writeTryQuotaError(w, http.StatusUnauthorized, "invalid guest credentials", 0, budget, 0)
                        return
                    }
                    sub = gsub
                } else {
                // #619: a RECOGNIZED static API key (the auth chain already
                // validated it and stamped Principal.KeyConfig) is a machine
                // caller — local daemons hold no identity JWT and with an
                // empty master key there is no exempt path, so the old
                // unconditional 401 broke every downstream daemon LLM call.
                // Meter the request under a stable key-derived sub instead of
                // rejecting: metering is preserved (never silently unmetered)
                // and the key's own budget applies like any other principal.
                if p := PrincipalFromContext(r.Context()); p != nil && p.KeyConfig != nil && p.KeyConfig.Name != "" {
                    sub = "key:" + p.KeyConfig.Name
                    slog.Info("try-quota: static key caller metered without identity token", "sub", sub)
                } else {
                    writeTryQuotaError(w, http.StatusUnauthorized, "identity token required",
                        0, budget, 0)
                    return
                }
                }
            } else {
                var err error
                sub, err = verifier.Verify(token, time.Now())
                if err != nil {
                    slog.Info("try-quota: identity token rejected", "error", err)
                    writeTryQuotaError(w, http.StatusUnauthorized, "invalid identity token",
                        0, budget, 0)
                    return
                }
            }
            if b, ok := meter.BudgetOverride(sub); ok {
                budget = settings.EffectiveBudget(sub, b, true)
            } else {
                budget = settings.EffectiveBudget(sub, 0, false)
            }
            est := estFallback
            if estimate != nil {
                if e := estimate(r); e > 0 {
                    est = e
                }
            }
            used := meter.UsedToday(sub, time.Now())
            // G3 soft limit: when this request pushes projected usage past
            // the configured percent of the budget, fire the alert once per
            // window (atomic in the store). Advisory only — never gates the
            // request; the hard reject below is unchanged.
            if settings.SoftLimitPercent > 0 && budget > 0 {
                soft := budget * settings.SoftLimitPercent / 100
                if soft > 0 && used+est >= soft && meter.MarkSoftAlerted(sub, time.Now()) {
                    slog.Warn("try-quota: soft budget threshold crossed",
                        "sub", sub, "window", settings.ResetWindow, "used", used, "estimate", est,
                        "budget", budget, "soft_limit_percent", settings.SoftLimitPercent)
                    postBudgetAlert(settings.AlertWebhook, sub, settings.ResetWindow, used+est, budget, settings.SoftLimitPercent)
                    if settings.EmitEvent != nil {
                        settings.EmitEvent("warn", "budget_soft_limit", map[string]any{
                            "sub":                sub,
                            "window":             settings.ResetWindow,
                            "used":               used + est,
                            "budget":             budget,
                            "soft_limit_percent": settings.SoftLimitPercent,
                        })
                    }
                }
            }
            if used+est > budget {
                // gateway#779: past the daily free budget a PAT user with a
                // positive wallet balance is admitted as a PAID call — the
                // wallet is charged at finalize on real usage (entry.TryQuotaPaid).
                // Zero balance gets 402 (payment required), not 429.
                if patIdent != nil {
                    if patIdent.Balance > 0 {
                        if entry := GetRequestLog(r.Context()); entry != nil {
                            entry.TryQuotaSub = sub
                            entry.TryQuotaEst = est
                            entry.TryQuotaPaid = true
                        }
                        slog.Info("try-quota: free budget exhausted, admitting paid wallet call",
                            "sub", sub, "used", used, "estimate", est, "budget", budget, "balance", patIdent.Balance)
                        next.ServeHTTP(w, r)
                        return
                    }
                    slog.Info("try-quota: free budget exhausted, wallet empty", "sub", sub, "used", used, "budget", budget)
                    writeTryQuotaError(w, http.StatusPaymentRequired, "daily free quota exhausted, top up required",
                        used, budget, est)
                    return
                }
                slog.Info("try-quota: daily budget exceeded", "sub", sub, "used", used, "estimate", est, "budget", budget)
                writeTryQuotaError(w, http.StatusTooManyRequests, "daily token quota exceeded",
                    used, budget, est)
                return
            }
            // Stamp the metering key + estimate onto the request-log entry
            // for the finalize-time accounting (requestlog.go).
            if entry := GetRequestLog(r.Context()); entry != nil {
                entry.TryQuotaSub = sub
                entry.TryQuotaEst = est
            }
            next.ServeHTTP(w, r)
        })
    }
}

// postBudgetAlert fires the G3 soft-limit webhook asynchronously: the
// request path must never wait on (or fail because of) alert delivery.
// Empty URL = log-only, the caller already logged the WARN. Delivery is
// best-effort: one attempt, 5s timeout, failure logged — no retry queue
// (an alert storm must not build state).
func postBudgetAlert(url, sub, window string, used, budget, softPct int) {
    if url == "" {
        return
    }
    payload := map[string]interface{}{
        "event":              "budget.soft_limit",
        "sub":                sub,
        "window":             window,
        "used":               used,
        "budget":             budget,
        "soft_limit_percent": softPct,
        "timestamp":          time.Now().UTC().Format(time.RFC3339),
    }
    body, err := json.Marshal(payload)
    if err != nil {
        return
    }
    safego.Go("try_quota_budget_alert", func() {
        client := &http.Client{
            Timeout:   5 * time.Second,
            Transport: httpx.TransportForBackend(config.BackendConfig{Type: "openai-compatible", BaseURL: url}),
        }
        req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
        if err != nil {
            slog.Warn("try-quota: budget alert webhook build failed", "error", err)
            return
        }
        req.Header.Set("Content-Type", "application/json")
        resp, err := client.Do(req)
        if err != nil {
            slog.Warn("try-quota: budget alert webhook delivery failed", "error", err)
            return
        }
        defer resp.Body.Close()
        if resp.StatusCode >= 400 {
            slog.Warn("try-quota: budget alert webhook rejected", "status", resp.StatusCode)
            return
        }
        slog.Info("try-quota: budget alert webhook delivered", "status", resp.StatusCode)
    })
}

// guestCredentials extracts the #999 guest key + signature pair from the
// dedicated guest headers. They deliberately stay separate from the identity
// token and Authorization planes: the guest contract is signed by the
// trusted caller's server, not by the end user.
func guestCredentials(r *http.Request) (string, string) {
    return strings.TrimSpace(r.Header.Get("X-Fusion-Guest-Key")),
        strings.TrimSpace(r.Header.Get("X-Fusion-Guest-Sig"))
}

// verifyGuestKey validates the HMAC-signed guest credentials (#999). The key
// must be exactly `anon:<uuid>` — guest subs can never collide with identity
// or key-plane subs. The signature is hex(HMAC-SHA256(secret, key)) compared
// in constant time. Any mismatch is a reject; the caller fail-closes.
func verifyGuestKey(key, sig, secret string) (string, bool) {
    if secret == "" || key == "" || sig == "" {
        return "", false
    }
    if !strings.HasPrefix(key, "anon:") || !validUUID(key[len("anon:"):]) {
        return "", false
    }
    mac := hmac.New(sha256.New, []byte(secret))
    mac.Write([]byte(key))
    want := hex.EncodeToString(mac.Sum(nil))
    if !hmac.Equal([]byte(sig), []byte(want)) {
        return "", false
    }
    return key, true
}

// validUUID checks the canonical 8-4-4-4-12 hex form (case-insensitive).
func validUUID(s string) bool {
    if len(s) != 36 {
        return false
    }
    for i, c := range s {
        switch i {
        case 8, 13, 18, 23:
            if c != '-' {
                return false
            }
        default:
            if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
                return false
            }
        }
    }
    return true
}

// identityToken extracts the fusion-identity credential from the dedicated
// X-Fusion-Identity-Token header. It deliberately does NOT read the
// Authorization header: extractAPIKey (auth chain) treats "Authorization:
// Bearer <token>" as the gateway API key with higher precedence than
// X-API-Key, so an identity JWT sent as Bearer would be hashed as an API key
// and rejected with 401 before this middleware ever runs. The dedicated
// header keeps the credential planes separated (gateway key vs identity
// subject); VerifyToken is still the only authority on its value.
func identityToken(r *http.Request) string {
    return strings.TrimSpace(r.Header.Get("X-Fusion-Identity-Token"))
}

// writeTryQuotaError emits the quota error shape used by the fusion-site
// routes ({"detail": ..., "quota": {...}}).
func writeTryQuotaError(w http.ResponseWriter, status int, detail string, used, budget, estimate int) {
    w.Header().Set("Content-Type", "application/json")
    w.WriteHeader(status)
    _ = json.NewEncoder(w).Encode(map[string]interface{}{
        "detail": detail,
        "quota": map[string]interface{}{
            "used":     used,
            "budget":   budget,
            "estimate": estimate,
        },
    })
}

// TryQuotaFinalize accounts one finished request: real upstream usage when
// the entry carries token counts, the pre-check estimate as the fallback
// (failed/canceled calls still consumed admission). Called from the outer
// withMiddleware defer AFTER FinalizeAndAppendLog.
func TryQuotaFinalize(entry *store.RequestLog, meter *tryquota.Store) {
    if meter == nil || entry == nil || entry.TryQuotaSub == "" {
        return
    }
    tokens := entry.TotalTokens
    if tokens <= 0 {
        // #528: a failed upstream call (status >= 400) produced no provider
        // usage — do not charge the admission estimate, or metered spend
        // diverges from actual provider billing on every failure. Real token
        // counts reported by the upstream are still metered above.
        if entry.StatusCode >= 400 {
            slog.Debug("try-quota: failed upstream call, estimate not charged",
                "sub", entry.TryQuotaSub, "status", entry.StatusCode)
            return
        }
        tokens = entry.TryQuotaEst
    }
    product := "web"
    if entry.Scenario != "" {
        product = entry.Scenario
    }
    meter.Record(entry.TryQuotaSub, tokens, tryquota.CallDetail{
        Time:    time.Now(),
        Model:   entry.Model,
        Backend: entry.ChannelType,
        Product: product,
        Tokens:  tokens,
    }, time.Now())
    if entry.TryQuotaSub != "" {
        slog.Debug("try-quota: usage accounted", "sub", entry.TryQuotaSub, "tokens", tokens, "model", entry.Model)
    }
}
