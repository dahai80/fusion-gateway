package middleware

import (
    "crypto/sha256"
    "crypto/subtle"
    "encoding/hex"
    "fmt"
    "log/slog"
    "net/http"
    "strings"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/adapter"
    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/exchange"
    "github.com/fusion-gateway/fusion-gateway/internal/logthrottle"
    "github.com/fusion-gateway/fusion-gateway/internal/observability"
    "github.com/fusion-gateway/fusion-gateway/internal/store"
)

// ExchangePath is the token-exchange endpoint (#595). An exchange-only key is
// valid on exactly this path and nowhere else.
const ExchangePath = "/auth/api/token/exchange"

// TokenVerifier validates a gateway-minted exchange token (#595). Satisfied
// by *exchange.Signer; nil when auth.token_exchange is disabled.
type TokenVerifier interface {
    Verify(token string) (*exchange.Claims, error)
}

type keyLookupStore interface {
    GetKeyByHash(hash string) (*store.APIKeyEntry, error)
    // GetTeamByKey resolves the tenant bound to a plaintext api key. Issue
    // #150 Gap1: the key->team binding lives in the store side-table but was
    // never consulted on the request path — a tenant-A key could reach
    // tenant-B's data via a spoofed X-Space-Id. Wired here so the gateway
    // derives an authoritative tenant from the credential itself.
    GetTeamByKey(apiKey string) (*store.Team, error)
}

// BackendKeyMatcher resolves a credential against a source outside the
// gateway's own key stores. #327: used to accept a local backend's api_key
// (e.g. fusion-mlx's fg-admin-key) when auth.accept_backend_keys is enabled —
// the operator opts in because a backend key then grants full gateway access.
type BackendKeyMatcher func(key string) *config.AuthKeyConfig

// #377: pollers (agent-studio daemon, plugin-console) re-present an
// unregistered key every ~30s; an unthrottled WARN per poll floods the log
// (~5.8k lines/day). Emit at most once per hash_prefix per 5 minutes with the
// suppressed count; the RecordAuthInvalidKey metric still fires per request so
// the signal is never lost.
var invalidKeyLogThrottle = logthrottle.New(5 * time.Minute)

func APIKeyAuth(cfg *config.AuthConfig) func(http.Handler) http.Handler {
    return APIKeyAuthWithStore(cfg, nil, nil)
}

func APIKeyAuthWithStore(cfg *config.AuthConfig, st keyLookupStore, verifier TokenVerifier, matchers ...BackendKeyMatcher) func(http.Handler) http.Handler {
    return APIKeyAuthWithPAT(cfg, st, verifier, nil, matchers...)
}

// APIKeyAuthWithPAT is the full chain entry (gateway#779): identical to
// APIKeyAuthWithStore plus a personal-access-token resolver tried after every
// gateway-issued credential plane has failed. The old signature stays as a
// wrapper so existing tests and callers are untouched.
func APIKeyAuthWithPAT(cfg *config.AuthConfig, st keyLookupStore, verifier TokenVerifier, pat PATResolver, matchers ...BackendKeyMatcher) func(http.Handler) http.Handler {
    return func(next http.Handler) http.Handler {
        return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
            ctx, p := EnsurePrincipal(r.Context())

            // withAdminOnly may have already bridged an admin-login JWT into a
            // Principal{AuthMethod:"admin-jwt"} (server/admin_handlers.go). The
            // API-key chain does not own that identity — skip key resolution so
            // it neither overwrites the bridged role nor 401-rejects a request
            // whose Bearer is an admin JWT rather than an API key. The admin
            // route's own IsAdmin gate has already authorized it.
            if p.AuthMethod == "admin-jwt" || p.AuthMethod == "shell-session" {
                next.ServeHTTP(w, r.WithContext(ctx))
                return
            }

            if !cfg.Enabled || cfg.Passthrough {
                next.ServeHTTP(w, r.WithContext(ctx))
                return
            }

            key := ExtractAPIKey(r)
            if key == "" {
                slog.Warn("missing api key", "path", r.URL.Path, "remote", r.RemoteAddr)
                http.Error(w, `{"error":{"message":"Missing API key","type":"auth_error"}}`, http.StatusUnauthorized)
                return
            }

            if cfg.MasterKey != "" && subtle.ConstantTimeCompare([]byte(cfg.MasterKey), []byte(key)) == 1 {
                slog.Info("master key authenticated", "path", r.URL.Path)
                p.AuthMethod = "apikey"
                p.IsMaster = true
                p.KeyConfig = &config.AuthKeyConfig{
                    Key:  cfg.MasterKey,
                    Name: "master",
                }
                StampAPIKeyName(ctx, "master")
                // #262 K2: master carries the "master" principal downstream.
                ctx = adapter.WithPrincipal(ctx, "master")
                next.ServeHTTP(w, r.WithContext(ctx))
                return
            }

            var matchedKey *config.AuthKeyConfig
            // #595: a credential in JWS compact form (two dots) that is not
            // any configured key is tried against the gateway's own exchange
            // signer. On success the minted claims become the effective key:
            // model allowlist, rate caps, and tenant are exactly the minting
            // key's, frozen at exchange time — a short-lived scoped token can
            // never widen its parent's scope.
            if verifier != nil && strings.Count(key, ".") == 2 {
                if claims, err := verifier.Verify(key); err == nil {
                    slog.Info("exchange token authenticated", "path", r.URL.Path, "sub", claims.Subject)
                    matchedKey = &config.AuthKeyConfig{
                        Key:           "",
                        Name:          claims.Subject,
                        AllowedModels: claims.Models,
                        RPM:           claims.RPM,
                        TPM:           claims.TPM,
                        TeamID:        claims.Tenant,
                    }
                }
            }

            for i := range cfg.APIKeys {
                if subtle.ConstantTimeCompare([]byte(cfg.APIKeys[i].Key), []byte(key)) == 1 {
                    matchedKey = &cfg.APIKeys[i]
                    break
                }
            }

            if matchedKey == nil && st != nil {
                grace := cfg.KeyRotationGrace
                if grace <= 0 {
                    grace = 24 * time.Hour
                }
                if kc, ok := lookupKeyByHash(st, key, grace); ok {
                    matchedKey = kc
                }
            }

            // #327: optional backend-key matchers run last, only when the
            // credential is not a gateway-issued key. A hit authenticates as a
            // legacy full-access key (empty scopes) named after the backend.
            if matchedKey == nil {
                for _, match := range matchers {
                    if match == nil {
                        continue
                    }
                    if kc := match(key); kc != nil {
                        slog.Info("backend api key authenticated", "path", r.URL.Path, "key_name", kc.Name)
                        matchedKey = kc
                        break
                    }
                }
            }

            // gateway#779: a fusion-identity personal access token (fmk_...)
            // is the last credential plane tried — only after no gateway key
            // matched. Resolver failure is fail-closed (503), distinct from a
            // plain invalid key so a user can tell an outage from a bad token.
            if matchedKey == nil && pat != nil && IsPATToken(key) {
                ident, err := pat.Resolve(r.Context(), key)
                if err != nil {
                    slog.Error("pat resolution failed (fail-closed)", "path", r.URL.Path, "error", err)
                    http.Error(w, `{"error":{"message":"token service unavailable","type":"auth_error"}}`, http.StatusServiceUnavailable)
                    return
                }
                if ident != nil {
                    p.PAT = ident
                    matchedKey = &config.AuthKeyConfig{
                        Key:    key,
                        Name:   "pat:" + ident.Sub,
                        TeamID: ident.TenantID,
                    }
                    slog.Info("personal access token authenticated", "path", r.URL.Path, "sub", ident.Sub, "unlimited", ident.Unlimited)
                }
            }

            if matchedKey == nil {
                // #282: surface the key's hash prefix in the 401 body and a
                // metric so a client stuck on a rotated/stale key can
                // self-diagnose without log access. 8 hex chars is not a
                // secret: it identifies the key family, never the key.
                sum := sha256.Sum256([]byte(key))
                prefix := hex.EncodeToString(sum[:])[:8]
                if allowed, suppressed := invalidKeyLogThrottle.AllowWithSuppressed(prefix); allowed {
                    if suppressed > 0 {
                        slog.Warn("invalid api key", "path", r.URL.Path, "remote", r.RemoteAddr, "hash_prefix", prefix, "suppressed", suppressed)
                    } else {
                        slog.Warn("invalid api key", "path", r.URL.Path, "remote", r.RemoteAddr, "hash_prefix", prefix)
                    }
                }
                observability.RecordAuthInvalidKey(prefix)
                http.Error(w, fmt.Sprintf(`{"error":{"message":"Invalid API key","type":"auth_error","key_hash_prefix":%q}}`, prefix), http.StatusUnauthorized)
                return
            }

            // #595: exchange-only credentials are valid on the exchange
            // endpoint and nowhere else. Enforced here (the single choke
            // point every authenticated /v1/* path flows through) so a
            // bootstrap credential cannot be replayed as a full-plane key.
            if matchedKey.ExchangeOnly && r.URL.Path != ExchangePath {
                slog.Warn("exchange-only key rejected on non-exchange path",
                    "key", matchedKey.Name, "path", r.URL.Path)
                observability.RecordAuthInvalidKey("exchange-only")
                http.Error(w, `{"error":{"message":"exchange-only credential is valid only for POST /auth/api/token/exchange","type":"auth_error"}}`, http.StatusUnauthorized)
                return
            }

            if matchedKey.ExpiresAt != "" {
                expiresAt, err := time.Parse(time.RFC3339, matchedKey.ExpiresAt)
                if err != nil {
                    slog.Error("invalid expires_at format for key", "key", matchedKey.Name, "expires_at", matchedKey.ExpiresAt)
                } else if time.Now().After(expiresAt) {
                    slog.Warn("expired api key", "key", matchedKey.Name, "expires_at", matchedKey.ExpiresAt)
                    http.Error(w, `{"error":{"message":"API key expired","type":"auth_error"}}`, http.StatusUnauthorized)
                    return
                }
            }

            p.AuthMethod = "apikey"
            p.IsMaster = false
            p.KeyConfig = matchedKey
            p.ModelModules = matchedKey.ModelModules
            // Stamp the resolved key name onto the request-log entry directly:
            // the Principal only reaches the DERIVED context (r.WithContext),
            // which the outer withMiddleware defer can never see when it
            // re-reads the original request's context — that is why
            // authenticated requests were logged as "anonymous".
            StampAPIKeyName(ctx, matchedKey.Name)
            // #150 Gap1: stamp the gateway-derived tenant onto the Principal so
            // downstream code (and the outbound X-Fusion-Tenant header) uses the
            // credential's binding, never a client-supplied X-Space-Id. RBAC
            // middleware may have already set p.Team from an OIDC claim — only
            // fill it when empty so the stronger OIDC-bound identity wins.
            if matchedKey.TeamID != "" && p.Team == nil {
                ti := &TeamInfo{
                    ID:   matchedKey.TeamID,
                    Name: matchedKey.TeamID,
                    Role: RoleInference,
                }
                // #159: carry the tenant's Tier tag so the 3-tier priority
                // queue can admit by tenant priority class. Best-effort: a
                // store miss leaves Tier empty (defaults to general via the
                // coarse-intent heuristic). #595: minted exchange tokens
                // carry a TeamID claim without a store (st may be nil).
                if st != nil {
                    if team, terr := st.GetTeamByKey(key); terr == nil && team != nil {
                        ti.Tier = team.Tier
                    }
                }
                p.Team = ti
            }
            // Attach the tenant to the ctx so adapter.InjectFusionHeaders
            // stamps X-Fusion-Tenant on every outbound upstream request.
            ctx = adapter.WithTenant(ctx, matchedKey.TeamID)
            // #262 K2: attach the resolved key name so InjectFusionHeaders
            // stamps X-Fusion-Principal (caller identity attribution).
            ctx = adapter.WithPrincipal(ctx, matchedKey.Name)
            slog.Debug("api key authenticated", "key", matchedKey.Name, "modules", matchedKey.ModelModules, "team", matchedKey.TeamID)
            next.ServeHTTP(w, r.WithContext(ctx))
        })
    }
}

func lookupKeyByHash(st keyLookupStore, key string, keyRotationGrace time.Duration) (*config.AuthKeyConfig, bool) {
    sum := sha256.Sum256([]byte(key))
    hash := hex.EncodeToString(sum[:])
    entry, err := st.GetKeyByHash(hash)
    // AH5 (audit P0): distinguish store-error from not-found. Previously both
    // branches collapsed into `return nil, false` — fail-closed (401) but
    // silent: a store outage looked identical to a wrong key, and a future
    // "tolerant" refactor (err!=nil → allow) would silently flip to fail-open.
    // Store errors stay fail-closed (no key resolved → 401) but are logged at
    // ERROR so an outage is observable and distinguishable from bad-credential
    // noise. Not-found (entry==nil, err==nil) stays a quiet 401.
    if err != nil {
        slog.Error("key store lookup failed (fail-closed: no key resolved)",
            "hash_prefix", hash[:8], "error", err)
        return nil, false
    }
    if entry == nil {
        return nil, false
    }
    if entry.Status != "" && entry.Status != "active" {
        slog.Warn("api key disabled", "key", entry.Name, "status", entry.Status)
        return nil, false
    }
    // #262 K2: dual-active rotation grace. The hash index carries both the
    // current and the pre-rotation hash; a presented key matching the
    // pre-rotation hash is accepted only inside the grace window.
    if hash != entry.KeyHash && hash == entry.KeyPrevHash {
        grace := keyRotationGrace
        if entry.KeyRotatedAt == nil || time.Since(*entry.KeyRotatedAt) > grace {
            slog.Warn("rotated api key presented outside the grace window", "key", entry.Name)
            return nil, false
        }
        slog.Info("pre-rotation api key accepted inside grace window", "key", entry.Name)
    }
    kc := &config.AuthKeyConfig{
        Key:             key,
        Name:            entry.Name,
        AllowedBackends: entry.AllowedBackends,
        AllowedModels:   entry.AllowedModels,
        ModelModules:    entry.ModelModules,
        Scopes:          entry.Scopes,
        RPM:             entry.RPM,
        TPM:             entry.TPM,
        BudgetLimit:     entry.BudgetLimit,
        DailyBudgetLimit: entry.DailyBudgetLimit,
    }
    if entry.ExpiresAt != nil && !entry.ExpiresAt.IsZero() {
        kc.ExpiresAt = entry.ExpiresAt.Format(time.RFC3339)
    }
    // #150 Gap1: derive the tenant from the credential's key->team binding.
    // The plaintext key is in hand here, and GetTeamByKey's side-table is
    // keyed by plaintext. A missing binding (legacy key, master key handled
    // above) is not an error — kc.TeamID stays empty and no tenant is
    // asserted downstream. A store error is logged but does not block auth
    // (fail-open on tenant metadata, fail-closed is the key lookup above);
    // the downstream X-Fusion-Tenant injection simply omits the header.
    if team, terr := st.GetTeamByKey(key); terr != nil {
        slog.Debug("no team binding for api key (tenant header omitted)",
            "key", entry.Name, "error", terr)
    } else if team != nil {
        kc.TeamID = team.ID
        slog.Debug("tenant resolved from api key binding",
            "key", entry.Name, "team", team.ID)
    }
    return kc, true
}

func CheckModelAllowlist(r *http.Request, model string) bool {
    p := PrincipalFromContext(r.Context())
    if p != nil && p.IsMaster {
        return true
    }

    if p == nil || p.KeyConfig == nil {
        return true
    }

    if len(p.KeyConfig.AllowedModels) == 0 {
        return true
    }

    modelLower := strings.ToLower(model)
    for _, allowed := range p.KeyConfig.AllowedModels {
        if allowed == "*" {
            return true
        }
        allowedLower := strings.ToLower(allowed)
        if allowedLower == modelLower {
            return true
        }
        if strings.HasSuffix(allowedLower, "*") && strings.HasPrefix(modelLower, allowedLower[:len(allowedLower)-1]) {
            return true
        }
    }

    return false
}

var validModuleSet = map[string]bool{
    "chat":   true,
    "code":   true,
    "design": true,
    "rag":    true,
    "agent":  true,
}

func ValidModule(module string) bool {
    return validModuleSet[module]
}

func CheckModelModuleAccess(r *http.Request, module string) bool {
    p := PrincipalFromContext(r.Context())
    if p == nil || p.IsMaster {
        return true
    }

    if len(p.ModelModules) == 0 {
        return true
    }

    for _, allowed := range p.ModelModules {
        if allowed == "*" || allowed == module {
            return true
        }
    }

    return false
}

func CheckBackendAccess(r *http.Request, backend string) bool {
    p := PrincipalFromContext(r.Context())
    if p == nil || p.IsMaster {
        return true
    }
    if p.KeyConfig == nil || len(p.KeyConfig.AllowedBackends) == 0 {
        return true
    }
    for _, allowed := range p.KeyConfig.AllowedBackends {
        if allowed == "*" || allowed == backend {
            return true
        }
    }
    return false
}

// ExtractAPIKey pulls the credential from the Authorization Bearer header
// or the x-api-key header. Exported for handlers that need the raw
// credential (e.g. the #973 profile endpoint resolves a team by key).
func ExtractAPIKey(r *http.Request) string {
    auth := r.Header.Get("Authorization")
    if strings.HasPrefix(auth, "Bearer ") {
        return strings.TrimPrefix(auth, "Bearer ")
    }

    if key := r.Header.Get("x-api-key"); key != "" {
        return key
    }

    return ""
}
