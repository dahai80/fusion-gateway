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
    mu                sync.Mutex
    sw                slidingWindow
    nextReservationID uint64
    lastAccess        time.Time
}

type slidingWindow struct {
    timestamps     []time.Time
    tokens         []int
    reservationIDs []uint64
    totalTokens    int
}

type AdmissionReservation = admissionReservation

type admissionReservation struct {
    rpmState *keyState
    tpmState *keyState
    rpmID    uint64
    tpmID    uint64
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
    winner := actual.(*keyState)
    winner.mu.Lock()
    winner.lastAccess = time.Now()
    winner.mu.Unlock()
    return winner
}

func NewAdmissionReservation() *AdmissionReservation {
    return &AdmissionReservation{}
}

// ReserveRPM records the exact state and ID for a later rejection rollback.
// Direct AllowRPM callers retain their existing signature and behavior.
func (rl *RateLimiter) ReserveRPM(reservation *AdmissionReservation, key string, rpm int) bool {
    return rl.reserveRPM(reservation, key, rpm)
}

func (rl *RateLimiter) reserveRPM(reservation *AdmissionReservation, key string, rpm int) bool {
    if rpm <= 0 {
        return true
    }
    ks := rl.getOrCreate(key + ":rpm")
    ks.mu.Lock()
    defer ks.mu.Unlock()
    if !allowRPMLocked(ks, rpm) {
        return false
    }
    reservation.rpmState = ks
    reservation.rpmID = ks.sw.reservationIDs[len(ks.sw.reservationIDs)-1]
    return true
}

func (rl *RateLimiter) ReserveTPM(reservation *AdmissionReservation, key string, tpm int, tokenCount int) bool {
    return rl.reserveTPM(reservation, key, tpm, tokenCount)
}

func (rl *RateLimiter) reserveTPM(reservation *AdmissionReservation, key string, tpm int, tokenCount int) bool {
    if tpm <= 0 || tokenCount <= 0 {
        return true
    }
    ks := rl.getOrCreate(key + ":tpm")
    ks.mu.Lock()
    defer ks.mu.Unlock()
    if !allowTPMLocked(ks, tpm, tokenCount) {
        return false
    }
    reservation.tpmState = ks
    reservation.tpmID = ks.sw.reservationIDs[len(ks.sw.reservationIDs)-1]
    return true
}

func (rl *RateLimiter) RollbackReservation(reservation *AdmissionReservation) {
    if reservation == nil {
        return
    }
    rl.rollbackReservation(*reservation)
}

func (rl *RateLimiter) rollbackReservation(reservation admissionReservation) {
    rollbackWindowReservation := func(ks *keyState, id uint64) {
        if ks == nil || id == 0 {
            return
        }
        ks.mu.Lock()
        rollbackReservationLocked(ks, id)
        ks.mu.Unlock()
    }
    rollbackWindowReservation(reservation.tpmState, reservation.tpmID)
    rollbackWindowReservation(reservation.rpmState, reservation.rpmID)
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
    rollbackLatestReservationLocked(ks)
    ks.mu.Unlock()
}

// RollbackTPM preserves the legacy latest-entry/caller-token semantics for
// existing direct callers. Request middleware uses exact reservation rollback
// so concurrent admissions cannot corrupt another request's accounting.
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
    n := len(ks.sw.timestamps)
    if n > 0 && len(ks.sw.tokens) == n && len(ks.sw.reservationIDs) == n {
        ks.sw.timestamps = ks.sw.timestamps[:n-1]
        ks.sw.tokens = ks.sw.tokens[:n-1]
        ks.sw.reservationIDs = ks.sw.reservationIDs[:n-1]
        ks.sw.totalTokens -= tokenCount
        if ks.sw.totalTokens < 0 {
            ks.sw.totalTokens = 0
        }
    }
    ks.mu.Unlock()
}

func rollbackLatestReservationLocked(ks *keyState) {
    if n := len(ks.sw.reservationIDs); n > 0 {
        id := ks.sw.reservationIDs[n-1]
        rollbackReservationLocked(ks, id)
    }
}

func (rl *RateLimiter) AllowRPM(key string, rpm int) bool {
    if rpm <= 0 {
        return true
    }
    ks := rl.getOrCreate(key + ":rpm")
    ks.mu.Lock()
    defer ks.mu.Unlock()
    return allowRPMLocked(ks, rpm)
}

func allowRPMLocked(ks *keyState, rpm int) bool {
    now := time.Now()
    windowStart := now.Add(-time.Minute)

    timestamps := ks.sw.timestamps[:0]
    reservationIDs := ks.sw.reservationIDs[:0]
    for i, timestamp := range ks.sw.timestamps {
        if timestamp.After(windowStart) {
            timestamps = append(timestamps, timestamp)
            reservationIDs = append(reservationIDs, ks.sw.reservationIDs[i])
        }
    }
    ks.sw.timestamps = timestamps
    ks.sw.reservationIDs = reservationIDs
    if len(ks.sw.timestamps) >= rpm {
        return false
    }
    ks.sw.timestamps = append(ks.sw.timestamps, now)
    ks.nextReservationID++
    if ks.nextReservationID == 0 {
        ks.nextReservationID++
    }
    ks.sw.reservationIDs = append(ks.sw.reservationIDs, ks.nextReservationID)
    return true
}

func (rl *RateLimiter) AllowTPM(key string, tpm int, tokenCount int) bool {
    if tpm <= 0 {
        return true
    }
    ks := rl.getOrCreate(key + ":tpm")
    ks.mu.Lock()
    defer ks.mu.Unlock()
    return allowTPMLocked(ks, tpm, tokenCount)
}

func allowTPMLocked(ks *keyState, tpm int, tokenCount int) bool {
    now := time.Now()
    windowStart := now.Add(-time.Minute)

    timestamps := ks.sw.timestamps[:0]
    tokens := ks.sw.tokens[:0]
    reservationIDs := ks.sw.reservationIDs[:0]
    totalTokens := 0
    for i, timestamp := range ks.sw.timestamps {
        if timestamp.After(windowStart) {
            timestamps = append(timestamps, timestamp)
            tokens = append(tokens, ks.sw.tokens[i])
            reservationIDs = append(reservationIDs, ks.sw.reservationIDs[i])
            totalTokens += ks.sw.tokens[i]
        }
    }
    ks.sw.timestamps = timestamps
    ks.sw.tokens = tokens
    ks.sw.reservationIDs = reservationIDs
    ks.sw.totalTokens = totalTokens
    if totalTokens+tokenCount > tpm {
        return false
    }
    ks.sw.timestamps = append(ks.sw.timestamps, now)
    ks.sw.tokens = append(ks.sw.tokens, tokenCount)
    ks.nextReservationID++
    if ks.nextReservationID == 0 {
        ks.nextReservationID++
    }
    ks.sw.reservationIDs = append(ks.sw.reservationIDs, ks.nextReservationID)
    ks.sw.totalTokens += tokenCount
    return true
}

func rollbackReservationLocked(ks *keyState, id uint64) {
    if id == 0 {
        return
    }
    index := -1
    for i := len(ks.sw.reservationIDs) - 1; i >= 0; i-- {
        if ks.sw.reservationIDs[i] == id {
            index = i
            break
        }
    }
    if index < 0 {
        return
    }
    if len(ks.sw.tokens) > 0 {
        ks.sw.totalTokens -= ks.sw.tokens[index]
        ks.sw.tokens = append(ks.sw.tokens[:index], ks.sw.tokens[index+1:]...)
    }
    ks.sw.timestamps = append(ks.sw.timestamps[:index], ks.sw.timestamps[index+1:]...)
    ks.sw.reservationIDs = append(ks.sw.reservationIDs[:index], ks.sw.reservationIDs[index+1:]...)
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
            if idle {
                if current, ok := rl.counters.Load(key); ok && current == ks {
                    rl.counters.Delete(key)
                }
            }
            ks.mu.Unlock()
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
            globalReservation := admissionReservation{}
            if !limiter.reserveRPM(&globalReservation, globalRPMKey, cfg.GlobalRPM) {
                slog.Warn("rate limit: global RPM exceeded", "global_rpm", cfg.GlobalRPM, "path", r.URL.Path)
                w.Header().Set("Retry-After", "1")
                w.Header().Set("X-RateLimit-Remaining", "0")
                http.Error(w, `{"error":{"message":"Rate limit exceeded (global RPM)","type":"rate_limit_error"}}`, http.StatusTooManyRequests)
                return
            }
            var keyCfg *config.AuthKeyConfig
            if p != nil {
                keyCfg = p.KeyConfig
            }
            if keyCfg == nil {
                if cfg.KeyEnforcement {
                    limiter.rollbackReservation(globalReservation)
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
                    anonymousReservation := admissionReservation{}
                    if !limiter.reserveRPM(&anonymousReservation, "anon:"+ip, cfg.AnonymousRPM) {
                        limiter.rollbackReservation(globalReservation)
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
                        if tokenCount > 0 {
                            if !limiter.reserveTPM(&globalReservation, globalTPMKey, cfg.GlobalTPM, tokenCount) {
                                limiter.rollbackReservation(anonymousReservation)
                                limiter.rollbackReservation(globalReservation)
                                slog.Warn("rate limit: global TPM exceeded", "global_tpm", cfg.GlobalTPM, "tokens", tokenCount, "path", r.URL.Path)
                                w.Header().Set("Retry-After", "1")
                                w.Header().Set("X-RateLimit-Remaining", "0")
                                http.Error(w, `{"error":{"message":"Rate limit exceeded (global TPM)","type":"rate_limit_error"}}`, http.StatusTooManyRequests)
                                return
                            }
                        }
                    }
                } else if cfg.GlobalTPM > 0 && tokFn != nil {
                    // No anonymous RPM cap configured — only the global
                    // windows bind this request.
                    tokenCount := tokFn(r)
                    if tokenCount > 0 {
                        if !limiter.reserveTPM(&globalReservation, globalTPMKey, cfg.GlobalTPM, tokenCount) {
                            limiter.rollbackReservation(globalReservation)
                            slog.Warn("rate limit: global TPM exceeded", "global_tpm", cfg.GlobalTPM, "tokens", tokenCount, "path", r.URL.Path)
                            w.Header().Set("Retry-After", "1")
                            w.Header().Set("X-RateLimit-Remaining", "0")
                            http.Error(w, `{"error":{"message":"Rate limit exceeded (global TPM)","type":"rate_limit_error"}}`, http.StatusTooManyRequests)
                            return
                        }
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

            keyReservation := admissionReservation{}
            if !limiter.reserveRPM(&keyReservation, keyName, keyCfg.RPM) {
                limiter.rollbackReservation(globalReservation)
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
            if tokenCount > 0 && cfg.GlobalTPM > 0 {
                if !limiter.reserveTPM(&globalReservation, globalTPMKey, cfg.GlobalTPM, tokenCount) {
                    limiter.rollbackReservation(keyReservation)
                    limiter.rollbackReservation(globalReservation)
                    slog.Warn("rate limit: global TPM exceeded", "key", keyName, "global_tpm", cfg.GlobalTPM, "tokens", tokenCount)
                    w.Header().Set("Retry-After", "1")
                    w.Header().Set("X-RateLimit-Remaining", "0")
                    http.Error(w, `{"error":{"message":"Rate limit exceeded (global TPM)","type":"rate_limit_error"}}`, http.StatusTooManyRequests)
                    return
                }
            }
            if tokenCount > 0 && keyCfg.TPM > 0 {
                if !limiter.reserveTPM(&keyReservation, keyName, keyCfg.TPM, tokenCount) {
                    // B12 (audit): do not let a TPM rejection also consume an RPM
                    // slot — rollback the timestamp AllowRPM just appended. #880:
                    // remove exactly this request's global and per-key reservations.
                    limiter.rollbackReservation(keyReservation)
                    limiter.rollbackReservation(globalReservation)
                    slog.Warn("rate limit: TPM exceeded", "key", keyName, "tpm", keyCfg.TPM, "tokens", tokenCount)
                    w.Header().Set("Retry-After", "1")
                    w.Header().Set("X-RateLimit-Remaining", "0")
                    http.Error(w, `{"error":{"message":"Rate limit exceeded (TPM)","type":"rate_limit_error"}}`, http.StatusTooManyRequests)
                    return
                }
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
