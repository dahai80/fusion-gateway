package middleware

// #999: guest metering mode (HMAC-signed guest key from trusted server-side
// callers) + per-sub budget resolution (override > sub_budgets > guest >
// global default).

import (
    "crypto/hmac"
    "crypto/sha256"
    "encoding/hex"
    "net/http"
    "net/http/httptest"
    "strings"
    "testing"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/store"
    "github.com/fusion-gateway/fusion-gateway/internal/tryquota"
)

const (
    tqGuestSecret = "guest-test-secret"
    tqGuestUUID   = "3b241101-e2bb-4255-8caf-4136c566a962"
    tqGuestKey    = "anon:" + tqGuestUUID
)

func tqGuestSign(secret, key string) string {
    mac := hmac.New(sha256.New, []byte(secret))
    mac.Write([]byte(key))
    return hex.EncodeToString(mac.Sum(nil))
}

func tqGuestRoundTrip(t *testing.T, h http.Handler, key, sig string) *httptest.ResponseRecorder {
    t.Helper()
    req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("{}"))
    entry := &store.RequestLog{}
    req = WithRequestLogContext(req, entry)
    if key != "" {
        req.Header.Set("X-Fusion-Guest-Key", key)
    }
    if sig != "" {
        req.Header.Set("X-Fusion-Guest-Sig", sig)
    }
    rec := httptest.NewRecorder()
    h.ServeHTTP(rec, req)
    return rec
}

func tqGuestCfgSrc(overrides func(*TryQuotaSettings)) TryQuotaConfigSource {
    return func() TryQuotaSettings {
        s := TryQuotaSettings{
            Enabled:          true,
            Budget:           500,
            Algorithm:        "hs256",
            Secret:           tqTestSecret,
            EstimateFallback: 1024,
            GuestSecret:      tqGuestSecret,
            GuestBudget:      100,
        }
        if overrides != nil {
            overrides(&s)
        }
        return s
    }
}

func TestTryQuotaGuestKeyValidAdmittedAndMetered(t *testing.T) {
    meter := tryquota.NewStore("")
    var entry *store.RequestLog
    h := tqHandler(tqGuestCfgSrc(func(s *TryQuotaSettings) { s.GuestBudget = 2000 }), meter, func(w http.ResponseWriter, r *http.Request) {
        entry = GetRequestLog(r.Context())
        w.WriteHeader(http.StatusOK)
    })
    rec := tqGuestRoundTrip(t, h, tqGuestKey, tqGuestSign(tqGuestSecret, tqGuestKey))
    if rec.Code != http.StatusOK {
        t.Fatalf("status = %d, want 200 (body %q)", rec.Code, rec.Body.String())
    }
    if entry == nil || entry.TryQuotaSub != tqGuestKey {
        t.Fatalf("metering sub = %+v, want %q", entry, tqGuestKey)
    }
}

func TestTryQuotaGuestKeyMissingSigRejected(t *testing.T) {
    meter := tryquota.NewStore("")
    h := tqHandler(tqGuestCfgSrc(nil), meter, func(w http.ResponseWriter, r *http.Request) {
        w.WriteHeader(http.StatusOK)
    })
    rec := tqGuestRoundTrip(t, h, tqGuestKey, "")
    if rec.Code != http.StatusUnauthorized {
        t.Fatalf("status = %d, want 401 (fail closed)", rec.Code)
    }
}

func TestTryQuotaGuestKeyBadSigRejected(t *testing.T) {
    meter := tryquota.NewStore("")
    h := tqHandler(tqGuestCfgSrc(nil), meter, func(w http.ResponseWriter, r *http.Request) {
        w.WriteHeader(http.StatusOK)
    })
    rec := tqGuestRoundTrip(t, h, tqGuestKey, tqGuestSign("wrong-secret", tqGuestKey))
    if rec.Code != http.StatusUnauthorized {
        t.Fatalf("status = %d, want 401", rec.Code)
    }
}

func TestTryQuotaGuestKeyBadFormatRejected(t *testing.T) {
    meter := tryquota.NewStore("")
    h := tqHandler(tqGuestCfgSrc(nil), meter, func(w http.ResponseWriter, r *http.Request) {
        w.WriteHeader(http.StatusOK)
    })
    // Correctly signed but the key is not anon:<uuid> — a valid signature on
    // a foreign sub shape must never meter under a non-anon identity.
    rec := tqGuestRoundTrip(t, h, "sub:someone@else", tqGuestSign(tqGuestSecret, "sub:someone@else"))
    if rec.Code != http.StatusUnauthorized {
        t.Fatalf("status = %d, want 401", rec.Code)
    }
}

func TestTryQuotaGuestBudgetAppliesToAnonOnly(t *testing.T) {
    meter := tryquota.NewStore("")
    meter.Record(tqGuestKey, 95, tryquota.CallDetail{Tokens: 95}, time.Now())
    h := tqHandler(tqGuestCfgSrc(nil), meter, func(w http.ResponseWriter, r *http.Request) {
        w.WriteHeader(http.StatusOK)
    })
    // est 1024 + used 95 > guest budget 100 → 429, not the global 500.
    rec := tqGuestRoundTrip(t, h, tqGuestKey, tqGuestSign(tqGuestSecret, tqGuestKey))
    _, quota := tqDecodeQuota(t, rec.Body.Bytes())
    if rec.Code != http.StatusTooManyRequests {
        t.Fatalf("status = %d, want 429", rec.Code)
    }
    if got := int(quota["budget"].(float64)); got != 100 {
        t.Fatalf("budget = %d, want guest budget 100", got)
    }
}

func TestTryQuotaGuestDisabledWhenSecretEmpty(t *testing.T) {
    meter := tryquota.NewStore("")
    h := tqHandler(tqGuestCfgSrc(func(s *TryQuotaSettings) { s.GuestSecret = "" }), meter, func(w http.ResponseWriter, r *http.Request) {
        w.WriteHeader(http.StatusOK)
    })
    rec := tqGuestRoundTrip(t, h, tqGuestKey, tqGuestSign(tqGuestSecret, tqGuestKey))
    if rec.Code != http.StatusUnauthorized {
        t.Fatalf("status = %d, want 401 (no secret = no guest plane)", rec.Code)
    }
}

func TestTryQuotaIdentityTokenWinsOverGuestHeaders(t *testing.T) {
    meter := tryquota.NewStore("")
    var entry *store.RequestLog
    h := tqHandler(tqGuestCfgSrc(func(s *TryQuotaSettings) { s.Budget = 2000 }), meter, func(w http.ResponseWriter, r *http.Request) {
        entry = GetRequestLog(r.Context())
        w.WriteHeader(http.StatusOK)
    })
    req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("{}"))
    req = WithRequestLogContext(req, &store.RequestLog{})
    req.Header.Set("X-Fusion-Identity-Token", tqMint(t, "user@identity", time.Now().Add(time.Hour)))
    req.Header.Set("X-Fusion-Guest-Key", tqGuestKey)
    req.Header.Set("X-Fusion-Guest-Sig", tqGuestSign(tqGuestSecret, tqGuestKey))
    rec := httptest.NewRecorder()
    h.ServeHTTP(rec, req)
    if rec.Code != http.StatusOK {
        t.Fatalf("status = %d, want 200", rec.Code)
    }
    if entry == nil || entry.TryQuotaSub != "user@identity" {
        t.Fatalf("metering sub = %+v, want identity sub", entry)
    }
}

func TestTryQuotaSettingsEffectiveBudgetOrder(t *testing.T) {
    s := TryQuotaSettings{Budget: 1000, GuestBudget: 100, SubBudgets: map[string]int{"user-a": 50, "anon:x": 200}}
    cases := []struct {
        sub      string
        override int
        has      bool
        want     int
    }{
        {"user-a", 0, false, 50},     // static map beats guest/default
        {"user-a", 10, true, 10},     // admin override beats everything
        {"anon:x", 0, false, 200},    // static map beats guest budget for anon subs too
        {tqGuestKey, 0, false, 100},  // guest budget for anon subs
        {"user-b", 0, false, 1000},   // global default
        {"user-b", 0, false, 1000},   // global default (repeat guard)
        {tqGuestKey, 0, false, 100},  // anon, no static entry
        {"anon:y", 0, false, 100},    // anon, no static entry (format only)
    }
    for i, c := range cases {
        got := s.EffectiveBudget(c.sub, c.override, c.has)
        if got != c.want {
            t.Fatalf("case %d sub=%q: budget = %d, want %d", i, c.sub, got, c.want)
        }
    }
    // 0-valued static entries are ignored (fall through to guest/default).
    s2 := TryQuotaSettings{Budget: 1000, GuestBudget: 100, SubBudgets: map[string]int{tqGuestKey: 0}}
    if got := s2.EffectiveBudget(tqGuestKey, 0, false); got != 100 {
        t.Fatalf("zero static entry ignored: budget = %d, want 100", got)
    }
}

func TestTryQuotaSubBudgetsAppliedInGate(t *testing.T) {
    meter := tryquota.NewStore("")
    h := tqHandler(tqGuestCfgSrc(func(s *TryQuotaSettings) {
        s.SubBudgets = map[string]int{"user-a": 50}
    }), meter, func(w http.ResponseWriter, r *http.Request) {
        w.WriteHeader(http.StatusOK)
    })
    req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("{}"))
    req = WithRequestLogContext(req, &store.RequestLog{})
    req.Header.Set("X-Fusion-Identity-Token", tqMint(t, "user-a", time.Now().Add(time.Hour)))
    rec := httptest.NewRecorder()
    h.ServeHTTP(rec, req)
    if rec.Code != http.StatusTooManyRequests {
        t.Fatalf("status = %d, want 429 (est 1024 > sub budget 50)", rec.Code)
    }
    _, quota := tqDecodeQuota(t, rec.Body.Bytes())
    if got := int(quota["budget"].(float64)); got != 50 {
        t.Fatalf("budget = %d, want sub_budgets 50", got)
    }
}

func TestTryQuotaFinalizeGuestSubRecorded(t *testing.T) {
    meter := tryquota.NewStore("")
    entry := &store.RequestLog{TryQuotaSub: tqGuestKey, TotalTokens: 30, StatusCode: 200, Model: "m", ChannelType: "local"}
    TryQuotaFinalize(entry, meter)
    if got := meter.UsedToday(tqGuestKey, time.Now()); got != 30 {
        t.Fatalf("guest usage = %d, want 30", got)
    }
    if got := meter.UsedToday("other-sub", time.Now()); got != 0 {
        t.Fatalf("leak into other sub: %d", got)
    }
}
