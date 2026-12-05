package middleware

// gateway#779: personal-access-token (PAT) resolution. A user PAT is a
// plaintext fmk_... credential minted by fusion-identity; the gateway
// resolves it server-side against the introspect endpoint (service-token
// gated) and caches the answer so the hot path does no per-request identity
// round-trip. The resolved view carries the metering identity (sub), the
// whitelist flag, and the tenant wallet balance.

import (
    "bytes"
    "context"
    "crypto/sha256"
    "encoding/hex"
    "encoding/json"
    "fmt"
    "log/slog"
    "net/http"
    "sync"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/httpx"
)

// PATIdentity is the resolved metering view of one personal access token.
type PATIdentity struct {
    Sub       string
    Username  string
    TenantID  string
    Unlimited bool
    Balance   int
}

// PATResolver resolves a plaintext fmk_ token. nil return (no error) means
// "not a PAT / unknown token" — the auth chain falls through to 401.
// A non-nil error means the resolver itself failed (identity unreachable):
// the auth chain treats it as fail-closed (no key resolved).
type PATResolver interface {
    Resolve(ctx context.Context, token string) (*PATIdentity, error)
}

const patTokenPrefix = "fmk_"

// IsPATToken reports whether a credential is in the PAT format. Purely
// syntactic — validity is decided by the introspect endpoint.
func IsPATToken(key string) bool {
    return len(key) > len(patTokenPrefix) && key[:len(patTokenPrefix)] == patTokenPrefix
}

type patCacheEntry struct {
    ident   *PATIdentity // nil = cached negative answer
    expires time.Time
}

// IdentityPATResolver resolves PATs against fusion-identity with a TTL cache
// keyed by the token hash (plaintext never stored as a map key longer than
// the request). Misses cache too: an unknown token replayed every poll cycle
// must not turn into an introspection flood.
type IdentityPATResolver struct {
    url      string
    token    string
    client   *http.Client
    ttl      time.Duration
    mu       sync.Mutex
    cache    map[string]patCacheEntry
    lastSweep time.Time
}

func NewIdentityPATResolver(cfg config.TokenEconomyConfig) *IdentityPATResolver {
    ttl := time.Duration(cfg.CacheTTLSecs) * time.Second
    if ttl <= 0 {
        ttl = 5 * time.Minute
    }
    if ttl > time.Hour {
        ttl = time.Hour
    }
    url := cfg.IdentityURL
    if url == "" {
        url = "http://127.0.0.1:11470"
    }
    // Introspect timeout: 3s default; deployments whose identity sits behind
    // a WAN tunnel (cross-region replica) raise it via introspect_timeout_secs.
    timeout := 3 * time.Second
    if cfg.IntrospectTimeoutSecs > 0 {
        timeout = time.Duration(cfg.IntrospectTimeoutSecs) * time.Second
    }
    return &IdentityPATResolver{
        url:    url,
        token:  cfg.ServiceToken,
        client: &http.Client{Timeout: timeout, Transport: httpx.TransportForBackend(config.BackendConfig{Type: "openai-compatible", BaseURL: url})},
        ttl:    ttl,
        cache:  map[string]patCacheEntry{},
    }
}

func (r *IdentityPATResolver) Resolve(ctx context.Context, token string) (*PATIdentity, error) {
    sum := sha256.Sum256([]byte(token))
    cacheKey := hex.EncodeToString(sum[:])
    now := time.Now()
    r.mu.Lock()
    if e, ok := r.cache[cacheKey]; ok && now.Before(e.expires) {
        r.mu.Unlock()
        return e.ident, nil
    }
    // Periodic sweep keeps revoked-then-recreated churn bounded; entries are
    // few (one per active user token) so a lazy pass is enough.
    if now.Sub(r.lastSweep) > time.Minute {
        for k, e := range r.cache {
            if now.After(e.expires) {
                delete(r.cache, k)
            }
        }
        r.lastSweep = now
    }
    r.mu.Unlock()

    ident, err := r.introspect(ctx, token)
    if err != nil {
        // Resolver failure is NOT cached — a transient identity blip must
        // not lock users out for the full TTL (fail-closed on the request,
        // retried on the next one).
        return nil, err
    }
    r.mu.Lock()
    r.cache[cacheKey] = patCacheEntry{ident: ident, expires: time.Now().Add(r.ttl)}
    r.mu.Unlock()
    return ident, nil
}

func (r *IdentityPATResolver) introspect(ctx context.Context, token string) (*PATIdentity, error) {
    body, err := json.Marshal(map[string]string{"token": token})
    if err != nil {
        return nil, err
    }
    req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.url+"/api/v1/personal-tokens/introspect", bytes.NewReader(body))
    if err != nil {
        return nil, err
    }
    req.Header.Set("Content-Type", "application/json")
    if r.token != "" {
        req.Header.Set("Authorization", "Bearer "+r.token)
    }
    resp, err := r.client.Do(req)
    if err != nil {
        return nil, fmt.Errorf("pat introspect unreachable: %w", err)
    }
    defer resp.Body.Close()
    if resp.StatusCode >= 500 {
        return nil, fmt.Errorf("pat introspect returned %d", resp.StatusCode)
    }
    var payload struct {
        Active         bool   `json:"active"`
        Sub            string `json:"sub"`
        Username       string `json:"username"`
        TenantID       string `json:"tenant_id"`
        QuotaUnlimited bool   `json:"quota_unlimited"`
        Balance        int    `json:"balance"`
    }
    if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
        // A malformed 200/4xx answer is treated as an inactive token, not a
        // resolver failure: identity is up and answered.
        slog.Warn("pat introspect: malformed response", "status", resp.StatusCode, "error", err)
        return nil, nil
    }
    if !payload.Active || payload.Sub == "" {
        return nil, nil
    }
    return &PATIdentity{
        Sub:       payload.Sub,
        Username:  payload.Username,
        TenantID:  payload.TenantID,
        Unlimited: payload.QuotaUnlimited,
        Balance:   payload.Balance,
    }, nil
}
