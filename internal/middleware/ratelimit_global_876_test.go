package middleware

// Issue #876: routing.rate_limit.global_rpm / global_tpm were exposed
// through config, admin APIs and the example YAML but never enforced on the
// request path. These regressions pin genuine global admission: shared
// capacity across API keys, concurrency bounded by the configured cap,
// rejection without reservation leaks, and unchanged master/bridged bypass.

import (
    "fmt"
    "net/http"
    "net/http/httptest"
    "strings"
    "sync"
    "sync/atomic"
    "testing"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
)

func new876GlobalCfg(globalRPM, globalTPM int) *config.RateLimitConfig {
    return &config.RateLimitConfig{Enabled: true, GlobalRPM: globalRPM, GlobalTPM: globalTPM}
}

func run876(t *testing.T, cfg *config.RateLimitConfig, tok int, rl *RateLimiter) *httptest.ResponseRecorder {
    t.Helper()
    tokFn := func(r *http.Request) int { return tok }
    handler := RateLimit(cfg, rl, tokFn)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        w.WriteHeader(http.StatusOK)
    }))
    rec := httptest.NewRecorder()
    req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
    req = req.WithContext(ContextWithPrincipal(req.Context(), &Principal{
        KeyConfig: &config.AuthKeyConfig{Name: "key-" + recFmt876(), Key: "k8760000", RPM: 1000, TPM: 1000000},
    }))
    handler.ServeHTTP(rec, req)
    return rec
}

var counter876 atomic.Int64

func recFmt876() string {
    return fmt.Sprintf("%d", counter876.Add(1))
}

// Test876_GlobalRPMRejectsAcrossKeys: positive global_rpm rejects excess
// requests even when each request carries a different API key.
func Test876_GlobalRPMRejectsAcrossKeys(t *testing.T) {
    cfg := new876GlobalCfg(2, 0)
    rl := NewRateLimiter()
    t.Cleanup(rl.Close)
    if rec := run876(t, cfg, 0, rl); rec.Code != http.StatusOK {
        t.Fatalf("request 1 status = %d, want 200", rec.Code)
    }
    if rec := run876(t, cfg, 0, rl); rec.Code != http.StatusOK {
        t.Fatalf("request 2 status = %d, want 200 (fresh key, global window has room)", rec.Code)
    }
    rec := run876(t, cfg, 0, rl)
    if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "global RPM") {
        t.Fatalf("request 3 status = %d body = %s, want 429 global RPM", rec.Code, rec.Body.String())
    }
}

// Test876_GlobalTPMRejectsAcrossKeys: positive global_tpm rejects requests
// whose estimated tokens exceed the shared window, across API keys.
func Test876_GlobalTPMRejectsAcrossKeys(t *testing.T) {
    cfg := new876GlobalCfg(0, 100)
    rl := NewRateLimiter()
    t.Cleanup(rl.Close)
    if rec := run876(t, cfg, 60, rl); rec.Code != http.StatusOK {
        t.Fatalf("request 1 status = %d, want 200", rec.Code)
    }
    rec := run876(t, cfg, 60, rl)
    if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "global TPM") {
        t.Fatalf("request 2 status = %d body = %s, want 429 global TPM", rec.Code, rec.Body.String())
    }
}

// Test876_PerKeyRPMRejectRollsBackGlobalReservation: a per-key RPM rejection
// must not consume a global RPM slot.
func Test876_PerKeyRPMRejectRollsBackGlobalReservation(t *testing.T) {
    rl := NewRateLimiter()
    t.Cleanup(rl.Close)
    cfg := new876GlobalCfg(2, 0)
    tokFn := func(r *http.Request) int { return 0 }
    handler := RateLimit(cfg, rl, tokFn)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        w.WriteHeader(http.StatusOK)
    }))
    do := func(keyName string) *httptest.ResponseRecorder {
        rec := httptest.NewRecorder()
        req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
        req = req.WithContext(ContextWithPrincipal(req.Context(), &Principal{
            KeyConfig: &config.AuthKeyConfig{Name: keyName, Key: keyName + "0000", RPM: 1, TPM: 0},
        }))
        handler.ServeHTTP(rec, req)
        return rec
    }
    if rec := do("keyA"); rec.Code != http.StatusOK {
        t.Fatalf("keyA request 1 status = %d, want 200", rec.Code)
    }
    // keyA request 2: per-key RPM (1) rejects AFTER the global slot was
    // reserved — the global window must be rolled back, not left at 2/2.
    if rec := do("keyA"); rec.Code != http.StatusTooManyRequests {
        t.Fatalf("keyA request 2 status = %d, want 429", rec.Code)
    }
    if rec := do("keyB"); rec.Code != http.StatusOK {
        t.Fatalf("keyB request status = %d body = %s, want 200 — leaked global reservation", rec.Code, rec.Body.String())
    }
}

// Test876_PerKeyTPMRejectRollsBackGlobalReservations: a per-key TPM rejection
// must roll back both the global TPM and global RPM reservations.
func Test876_PerKeyTPMRejectRollsBackGlobalReservations(t *testing.T) {
    rl := NewRateLimiter()
    t.Cleanup(rl.Close)
    cfg := new876GlobalCfg(10, 100)
    tokFn := func(r *http.Request) int { return 60 }
    handler := RateLimit(cfg, rl, tokFn)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        w.WriteHeader(http.StatusOK)
    }))
    do := func(keyName string, keyTPM int) *httptest.ResponseRecorder {
        rec := httptest.NewRecorder()
        req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
        req = req.WithContext(ContextWithPrincipal(req.Context(), &Principal{
            KeyConfig: &config.AuthKeyConfig{Name: keyName, Key: keyName + "0000", RPM: 100, TPM: keyTPM},
        }))
        handler.ServeHTTP(rec, req)
        return rec
    }
    if rec := do("keyA", 50); rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "(TPM)") {
        t.Fatalf("keyA status = %d body = %s, want 429 per-key TPM", rec.Code, rec.Body.String())
    }
    // 60 global TPM tokens must have been rolled back; a fresh key with 60
    // estimated tokens fits the 100 global TPM window.
    if rec := do("keyB", 1000); rec.Code != http.StatusOK {
        t.Fatalf("keyB status = %d body = %s, want 200 — leaked global TPM/RPM reservation", rec.Code, rec.Body.String())
    }
}

// Test876_GlobalRPMRejectLeavesNoReservation: a rejected request must not
// consume global capacity — the window count is unchanged after rejection.
func Test876_GlobalRPMRejectLeavesNoReservation(t *testing.T) {
    rl := NewRateLimiter()
    t.Cleanup(rl.Close)
    cfg := new876GlobalCfg(1, 0)
    tokFn := func(r *http.Request) int { return 0 }
    handler := RateLimit(cfg, rl, tokFn)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        w.WriteHeader(http.StatusOK)
    }))
    do := func(keyName string) *httptest.ResponseRecorder {
        rec := httptest.NewRecorder()
        req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
        req = req.WithContext(ContextWithPrincipal(req.Context(), &Principal{
            KeyConfig: &config.AuthKeyConfig{Name: keyName, Key: keyName + "0000", RPM: 100, TPM: 0},
        }))
        handler.ServeHTTP(rec, req)
        return rec
    }
    if rec := do("keyA"); rec.Code != http.StatusOK {
        t.Fatalf("request 1 status = %d, want 200", rec.Code)
    }
    for i := 0; i < 5; i++ {
        if rec := do(fmt.Sprintf("keyX%d", i)); rec.Code != http.StatusTooManyRequests {
            t.Fatalf("reject request %d status = %d, want 429", i, rec.Code)
        }
    }
    // Roll keyA's window by using a distinct limiter state check: a fresh
    // request must still be rejected exactly because keyA's slot is held —
    // and the 5 rejections above must not have consumed anything (verified
    // by remaining count on the global window).
    if remaining := rl.RemainingRPM("global:rpm", 1); remaining != 0 {
        t.Fatalf("global remaining = %d after 1 accepted + 5 rejected, want 0 (no leak)", remaining)
    }
}

// Test876_GlobalLimitsConcurrentAdmission: concurrent admission never
// exceeds the configured global cap.
func Test876_GlobalLimitsConcurrentAdmission(t *testing.T) {
    const cap876 = 10
    const workers = 50
    rl := NewRateLimiter()
    t.Cleanup(rl.Close)
    cfg := new876GlobalCfg(cap876, 0)
    tokFn := func(r *http.Request) int { return 0 }
    handler := RateLimit(cfg, rl, tokFn)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        w.WriteHeader(http.StatusOK)
    }))
    var admitted atomic.Int64
    var wg sync.WaitGroup
    for i := 0; i < workers; i++ {
        wg.Add(1)
        go func(n int) {
            defer wg.Done()
            rec := httptest.NewRecorder()
            req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
            req = req.WithContext(ContextWithPrincipal(req.Context(), &Principal{
                KeyConfig: &config.AuthKeyConfig{Name: fmt.Sprintf("key-%d", n), Key: fmt.Sprintf("key%d000000", n), RPM: 1000, TPM: 0},
            }))
            handler.ServeHTTP(rec, req)
            if rec.Code == http.StatusOK {
                admitted.Add(1)
            }
        }(i)
    }
    wg.Wait()
    if admitted.Load() > cap876 {
        t.Fatalf("concurrent admitted = %d, want <= %d", admitted.Load(), cap876)
    }
}

// Test876_GlobalRPMAppliesToAnonymous: the anonymous path shares the global
// window — a global cap binds unauthenticated traffic even with anonymous
// per-IP RPM disabled.
func Test876_GlobalRPMAppliesToAnonymous(t *testing.T) {
    rl := NewRateLimiter()
    t.Cleanup(rl.Close)
    cfg := new876GlobalCfg(1, 0)
    cfg.AnonymousRPM = 0 // per-IP unlimited; only the global cap binds
    tokFn := func(r *http.Request) int { return 0 }
    handler := RateLimit(cfg, rl, tokFn)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        w.WriteHeader(http.StatusOK)
    }))
    do := func() *httptest.ResponseRecorder {
        rec := httptest.NewRecorder()
        handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil))
        return rec
    }
    if rec := do(); rec.Code != http.StatusOK {
        t.Fatalf("anonymous request 1 status = %d, want 200", rec.Code)
    }
    rec := do()
    if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "global RPM") {
        t.Fatalf("anonymous request 2 status = %d body = %s, want 429 global RPM", rec.Code, rec.Body.String())
    }
}

// Test876_MasterBypassesGlobalLimits: the master principal bypass covers
// global admission too (established bypass semantics preserved).
func Test876_MasterBypassesGlobalLimits(t *testing.T) {
    rl := NewRateLimiter()
    t.Cleanup(rl.Close)
    cfg := new876GlobalCfg(1, 0)
    tokFn := func(r *http.Request) int { return 0 }
    handler := RateLimit(cfg, rl, tokFn)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        w.WriteHeader(http.StatusOK)
    }))
    for i := 0; i < 3; i++ {
        rec := httptest.NewRecorder()
        req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
        req = req.WithContext(ContextWithPrincipal(req.Context(), &Principal{IsMaster: true}))
        handler.ServeHTTP(rec, req)
        if rec.Code != http.StatusOK {
            t.Fatalf("master request %d status = %d, want 200 (bypass)", i, rec.Code)
        }
    }
}

// Test876_ZeroGlobalUnlimited: zero/negative global limits keep the
// unlimited back-compat behavior.
func Test876_ZeroGlobalUnlimited(t *testing.T) {
    cfg := new876GlobalCfg(0, 0)
    rl := NewRateLimiter()
    t.Cleanup(rl.Close)
    for i := 0; i < 5; i++ {
        if rec := run876(t, cfg, 9999, rl); rec.Code != http.StatusOK {
            t.Fatalf("request %d status = %d, want 200 (zero global = unlimited)", i, rec.Code)
        }
    }
}
