package middleware

import (
    "context"
    "log/slog"
    "net"
    "net/http"
    "sync"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/lifecycle"
)

type RateLimiter struct {
    counters sync.Map // map[string]*keyState
    // R1: lifecycle.Worker wrapping the idle-cleanup goroutine so Server.Shutdown
    // can Stop (cancel + join) it instead of leaking on shutdown.
    cleanupWorker *lifecycle.Worker
}

// Close stops the background idle-cleanup goroutine (R1). Idempotent; safe to
// call from Server.Shutdown. Before R1 the cleanup ticker leaked on shutdown.
func (rl *RateLimiter) Close() {
    if rl == nil || rl.cleanupWorker == nil {
        return
    }
    rl.cleanupWorker.Stop()
    rl.cleanupWorker = nil
}

type contextKey string

const RequestIDKey contextKey = "request_id"

type keyState struct {
    mu         sync.Mutex
    sw         slidingWindow
    lastAccess time.Time
}

type slidingWindow struct {
    timestamps  []time.Time
    tokens      []int
    totalTokens int
}

func NewRateLimiter() *RateLimiter {
    rl := &RateLimiter{}
    // R1: launch cleanup through lifecycle.Worker so Shutdown can Stop (cancel
    // + join) it instead of leaking. H3 panic-restart inherited from Worker.
    rl.cleanupWorker = lifecycle.Start(context.Background(), "ratelimit_cleanup_idle", rl.cleanupIdle)
    return rl
}

func (rl *RateLimiter) getOrCreate(key string) *keyState {
    if v, ok := rl.counters.Load(key); ok {
        ks := v.(*keyState)
        // B3 (audit): lastAccess is read by cleanupIdle under ks.mu — the
        // write must hold the same lock or the race detector fires.
        ks.mu.Lock()
        ks.lastAccess = time.Now()
        ks.mu.Unlock()
        return ks
    }
    ks := &keyState{lastAccess: time.Now()}
    actual, _ := rl.counters.LoadOrStore(key, ks)
    return actual.(*keyState)
}

// RollbackRPM returns the most recent RPM slot taken by AllowRPM (audit B12:
// a key rejected by TPM must not also burn an RPM slot — the TPM check runs
// after AllowRPM has already appended a timestamp). No-op when the key has no
// state or the window is empty.
func (rl *RateLimiter) RollbackRPM(key string, rpm int) {
    if rpm <= 0 {
        return
    }
    v, ok := rl.counters.Load(key + ":rpm")
    if !ok {
        return
    }
    ks := v.(*keyState)
    ks.mu.Lock()
    if n := len(ks.sw.timestamps); n > 0 {
        ks.sw.timestamps = ks.sw.timestamps[:n-1]
    }
    ks.mu.Unlock()
}

// RollbackTPM returns the most recent TPM reservation taken by AllowTPM
// (#876: a request rejected by a later admission layer must not keep the
// global TPM tokens it reserved). No-op when the key has no state or the
// window is empty.
func (rl *RateLimiter) RollbackTPM(key string, tpm int, tokenCount int) {
    if tpm <= 0 {
        return
    }
    v, ok := rl.counters.Load(key + ":tpm")
    if !ok {
        return
    }
    ks := v.(*keyState)
    ks.mu.Lock()
    if n := len(ks.sw.timestamps); n > 0 {
        ks.sw.timestamps = ks.sw.timestamps[:n-1]
        ks.sw.tokens = ks.sw.tokens[:n-1]
        ks.sw.totalTokens -= tokenCount
        if ks.sw.totalTokens < 0 {
            ks.sw.totalTokens = 0
        }
    }
    ks.mu.Unlock()
}

func (rl *RateLimiter) AllowRPM(key string, rpm int) bool {
    if rpm <= 0 {
        return true
    }
    ks := rl.getOrCreate(key + ":rpm")
    ks.mu.Lock()
    defer ks.mu.Unlock()

    now := time.Now()
    windowStart := now.Add(-time.Minute)

    filtered := ks.sw.timestamps[:0]
    for _, t := range ks.sw.timestamps {
        if t.After(windowStart) {
            filtered = append(filtered, t)
        }
    }
    ks.sw.timestamps = filtered

    if len(ks.sw.timestamps) >= rpm {
        return false
    }

    ks.sw.timestamps = append(ks.sw.timestamps, now)
    return true
}

func (rl *RateLimiter) AllowTPM(key string, tpm int, tokenCount int) bool {
    if tpm <= 0 {
        return true
    }
    ks := rl.getOrCreate(key + ":tpm")
    ks.mu.Lock()
    defer ks.mu.Unlock()

    now := time.Now()
    windowStart := now.Add(-time.Minute)

    filteredTs := ks.sw.timestamps[:0]
    filteredTok := ks.sw.tokens[:0]
    totalTokens := 0
    for i, t := range ks.sw.timestamps {
        if t.After(windowStart) {
            filteredTs = append(filteredTs, t)
            filteredTok = append(filteredTok, ks.sw.tokens[i])
            totalTokens += ks.sw.tokens[i]
        }
    }
    ks.sw.timestamps = filteredTs
    ks.sw.tokens = filteredTok
    ks.sw.totalTokens = totalTokens

    if ks.sw.totalTokens+tokenCount > tpm {
        return false
    }

    ks.sw.timestamps = append(ks.sw.timestamps, now)
    ks.sw.tokens = append(ks.sw.tokens, tokenCount)
    ks.sw.totalTokens += tokenCount
    return true
}

func (rl *RateLimiter) RemainingRPM(key string, rpm int) int {
    if rpm <= 0 {
        return -1
    }
    ks := rl.getOrCreate(key + ":rpm")
    ks.mu.Lock()
    defer ks.mu.Unlock()

    now := time.Now()
    windowStart := now.Add(-time.Minute)

    count := 0
    for _, t := range ks.sw.timestamps {
        if t.After(windowStart) {
            count++
        }
    }
    remaining := rpm - count
    if remaining < 0 {
        return 0
    }
    return remaining
}

// cleanupIdle removes idle key states to prevent memory leak
func (rl *RateLimiter) cleanupIdle(ctx context.Context) {
    ticker := time.NewTicker(5 * time.Minute)
    defer ticker.Stop()
    for {
        select {
        case <-ctx.Done():
            // R1: honor shutdown so cleanup exits and Shutdown joins it.
            return
        case <-ticker.C:
        }
        now := time.Now()
        rl.counters.Range(func(key, value interface{}) bool {
            ks := value.(*keyState)
            ks.mu.Lock()
            idle := now.Sub(ks.lastAccess) > 10*time.Minute
            ks.mu.Unlock()
            if idle {
                rl.counters.Delete(key)
            }
            return true
        })
    }
}

const (
    // #876: shared windows backing routing.rate_limit.global_rpm / global_tpm.
    // One window per gateway process (in-memory limiter), shared across every
    // non-bypassed principal.
    globalRPMKey = "global:rpm"
    globalTPMKey = "global:tpm"
)

// RateLimit enforces global (#876), per-key and anonymous-per-IP RPM/TPM
// windows, in that order. tokFn estimates the request's token count for the
// TPM windows (audit A4: wiring nil disabled TPM enforcement entirely); it is
// invoked when either the key or the global TPM cap is positive, so traffic
// under no TPM cap pays no estimation cost. Every later rejection rolls back
// the reservations taken above it (audit B12 + #876): a request rejected by
// any layer must leave no global or per-key RPM/TPM residue.
func RateLimit(cfg *config.RateLimitConfig, limiter *RateLimiter, tokFn func(r *http.Request) int) func(http.Handler) http.Handler {
    return func(next http.Handler) http.Handler {
        return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
            if !cfg.Enabled {
                next.ServeHTTP(w, r)
                return
            }

            // 硬伤1 fix: read from Principal instead of scattered context keys
            p := PrincipalFromContext(r.Context())
            if p != nil && p.IsMaster {
                next.ServeHTTP(w, r)
                return
            }
            // #216: bridged management-plane identities (admin-login JWT and
            // shell-session) carry no inference API key — key-based rate limit
            // does not apply to them. Their authorization was already decided
            // by the admin gate (withAdminOnly / admin requireAdminRole) before
            // this middleware runs.
            if p != nil && (p.AuthMethod == "admin-jwt" || p.AuthMethod == "shell-session") {
                next.ServeHTTP(w, r)
                return
            }

            // #876: global admission first — one process-wide window shared by
            // every keyed and anonymous request. Master/bridged bypasses above
            // are unchanged; zero/negative values keep unlimited behavior.
            globalRPMHeld := false
            if cfg.GlobalRPM > 0 {
                if !limiter.AllowRPM(globalRPMKey, cfg.GlobalRPM) {
                    slog.Warn("rate limit: global RPM exceeded", "global_rpm", cfg.GlobalRPM, "path", r.URL.Path)
                    w.Header().Set("Retry-After", "1")
                    w.Header().Set("X-RateLimit-Remaining", "0")
                    http.Error(w, `{"error":{"message":"Rate limit exceeded (global RPM)","type":"rate_limit_error"}}`, http.StatusTooManyRequests)
                    return
                }
                globalRPMHeld = true
            }
            rollbackGlobalRPM := func() {
                if globalRPMHeld {
                    limiter.RollbackRPM(globalRPMKey, cfg.GlobalRPM)
                    globalRPMHeld = false
                }
            }

            var keyCfg *config.AuthKeyConfig
            if p != nil {
                keyCfg = p.KeyConfig
            }
            if keyCfg == nil {
                if cfg.KeyEnforcement {
                    rollbackGlobalRPM()
                    slog.Warn("rate limit: no key config in context, denying", "path", r.URL.Path)
                    http.Error(w, `{"error":{"message":"Rate limit: no API key","type":"rate_limit_error"}}`, http.StatusTooManyRequests)
                    return
                }
                // N5 (audit): anonymous path (no key) was fully unlimited — a
                // single unauthenticated host could fan out unbounded requests.
                // Apply a per-IP RPM cap when anonymous_rpm > 0. Master already
                // bypassed above. 0 keeps the unlimited back-compat behavior.
                if cfg.AnonymousRPM > 0 {
                    ip := clientIP(r)
                    if !limiter.AllowRPM("anon:"+ip, cfg.AnonymousRPM) {
                        rollbackGlobalRPM()
                        slog.Warn("rate limit: anonymous RPM exceeded", "ip", ip, "rpm", cfg.AnonymousRPM, "path", r.URL.Path)
                        w.Header().Set("Retry-After", "1")
                        w.Header().Set("X-RateLimit-Remaining", "0")
                        http.Error(w, `{"error":{"message":"Rate limit exceeded (anonymous RPM)","type":"rate_limit_error"}}`, http.StatusTooManyRequests)
                        return
                    }
                    remaining := limiter.RemainingRPM("anon:"+ip, cfg.AnonymousRPM)
                    if remaining >= 0 {
                        w.Header().Set("X-RateLimit-Remaining", formatInt(remaining))
                    }
                    // #876: the global TPM window also binds anonymous traffic;
                    // on its rejection the anonymous RPM slot rolls back too.
                    if cfg.GlobalTPM > 0 && tokFn != nil {
                        tokenCount := tokFn(r)
                        if tokenCount > 0 && !limiter.AllowTPM(globalTPMKey, cfg.GlobalTPM, tokenCount) {
                            limiter.RollbackRPM("anon:"+ip, cfg.AnonymousRPM)
                            rollbackGlobalRPM()
                            slog.Warn("rate limit: global TPM exceeded", "global_tpm", cfg.GlobalTPM, "tokens", tokenCount, "path", r.URL.Path)
                            w.Header().Set("Retry-After", "1")
                            w.Header().Set("X-RateLimit-Remaining", "0")
                            http.Error(w, `{"error":{"message":"Rate limit exceeded (global TPM)","type":"rate_limit_error"}}`, http.StatusTooManyRequests)
                            return
                        }
                    }
                } else if cfg.GlobalTPM > 0 && tokFn != nil {
                    // No anonymous RPM cap configured — only the global
                    // windows bind this request.
                    tokenCount := tokFn(r)
                    if tokenCount > 0 && !limiter.AllowTPM(globalTPMKey, cfg.GlobalTPM, tokenCount) {
                        rollbackGlobalRPM()
                        slog.Warn("rate limit: global TPM exceeded", "global_tpm", cfg.GlobalTPM, "tokens", tokenCount, "path", r.URL.Path)
                        w.Header().Set("Retry-After", "1")
                        w.Header().Set("X-RateLimit-Remaining", "0")
                        http.Error(w, `{"error":{"message":"Rate limit exceeded (global TPM)","type":"rate_limit_error"}}`, http.StatusTooManyRequests)
                        return
                    }
                }
                next.ServeHTTP(w, r)
                return
            }

            keyName := keyCfg.Name
            if keyName == "" {
                if len(keyCfg.Key) >= 8 {
                    keyName = keyCfg.Key[:8]
                } else {
                    keyName = keyCfg.Key
                }
            }

            if !limiter.AllowRPM(keyName, keyCfg.RPM) {
                rollbackGlobalRPM()
                slog.Warn("rate limit: RPM exceeded", "key", keyName, "rpm", keyCfg.RPM)
                w.Header().Set("Retry-After", "1")
                w.Header().Set("X-RateLimit-Remaining", "0")
                http.Error(w, `{"error":{"message":"Rate limit exceeded (RPM)","type":"rate_limit_error"}}`, http.StatusTooManyRequests)
                return
            }

            tokenCount := 0
            if tokFn != nil && (keyCfg.TPM > 0 || cfg.GlobalTPM > 0) {
                tokenCount = tokFn(r)
            }
            globalTPMHeld := false
            if tokenCount > 0 && cfg.GlobalTPM > 0 {
                if !limiter.AllowTPM(globalTPMKey, cfg.GlobalTPM, tokenCount) {
                    rollbackGlobalRPM()
                    limiter.RollbackRPM(keyName, keyCfg.RPM)
                    slog.Warn("rate limit: global TPM exceeded", "key", keyName, "global_tpm", cfg.GlobalTPM, "tokens", tokenCount)
                    w.Header().Set("Retry-After", "1")
                    w.Header().Set("X-RateLimit-Remaining", "0")
                    http.Error(w, `{"error":{"message":"Rate limit exceeded (global TPM)","type":"rate_limit_error"}}`, http.StatusTooManyRequests)
                    return
                }
                globalTPMHeld = true
            }
            if tokenCount > 0 && !limiter.AllowTPM(keyName, keyCfg.TPM, tokenCount) {
                slog.Warn("rate limit: TPM exceeded", "key", keyName, "tpm", keyCfg.TPM, "tokens", tokenCount)
                // B12 (audit): do not let a TPM rejection also consume an RPM
                // slot — rollback the timestamp AllowRPM just appended. #876:
                // the global RPM/TPM reservations taken above roll back too.
                limiter.RollbackRPM(keyName, keyCfg.RPM)
                if globalTPMHeld {
                    limiter.RollbackTPM(globalTPMKey, cfg.GlobalTPM, tokenCount)
                }
                rollbackGlobalRPM()
                w.Header().Set("Retry-After", "1")
                w.Header().Set("X-RateLimit-Remaining", "0")
                http.Error(w, `{"error":{"message":"Rate limit exceeded (TPM)","type":"rate_limit_error"}}`, http.StatusTooManyRequests)
                return
            }

            remaining := limiter.RemainingRPM(keyName, keyCfg.RPM)
            if remaining >= 0 {
                w.Header().Set("X-RateLimit-Remaining", formatInt(remaining))
            }

            next.ServeHTTP(w, r)
        })
    }
}

// clientIP extracts the connecting peer's IP from r.RemoteAddr, stripping the
// port. Used by the N5 anonymous per-IP rate limiter. Deliberately ignores
// X-Forwarded-For / X-Real-IP: trusting a client-supplied forward header for a
// rate-limit key lets an attacker rotate the header to evade the cap. The
// gateway is the ingress in the local-first deployment, so RemoteAddr is the
// real peer. If a trusted reverse proxy fronts the gateway, IP derivation can
// be revisited — but never trust the header unconditionally.
func clientIP(r *http.Request) string {
    host, _, err := net.SplitHostPort(r.RemoteAddr)
    if err != nil {
        return r.RemoteAddr
    }
    return host
}

func formatInt(v int) string {
    if v == 0 {
        return "0"
    }
    buf := make([]byte, 0, 12)
    negative := v < 0
    if negative {
        v = -v
    }
    for v > 0 {
        buf = append(buf, byte('0'+v%10))
        v /= 10
    }
    if negative {
        buf = append(buf, '-')
    }
    for i, j := 0, len(buf)-1; i < j; i, j = i+1, j-1 {
        buf[i], buf[j] = buf[j], buf[i]
    }
    return string(buf)
}
