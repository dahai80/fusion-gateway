package middleware

// gateway#779: personal-access-token plane. Auth chain resolves fmk_...
// credentials through a PATResolver (last plane tried, fail-closed on
// resolver errors); the try-quota gate meters PAT principals under their
// identity sub, skips whitelist users, admits paid calls past the free
// budget, and 402s an empty wallet.

import (
    "context"
    "errors"
    "net/http"
    "net/http/httptest"
    "strings"
    "testing"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/store"
    "github.com/fusion-gateway/fusion-gateway/internal/tryquota"
)

type fakePATResolver struct {
    ident *PATIdentity
    err   error
    calls int
}

func (f *fakePATResolver) Resolve(ctx context.Context, token string) (*PATIdentity, error) {
    f.calls++
    return f.ident, f.err
}

func patAuthHandler(pat PATResolver, next http.HandlerFunc) http.Handler {
    cfg := &config.AuthConfig{Enabled: true, APIKeys: []config.AuthKeyConfig{{Key: "k-static", Name: "static"}}}
    return APIKeyAuthWithPAT(cfg, nil, nil, pat)(http.HandlerFunc(next))
}

func Test779_PATAuthenticatesAndStampsPrincipal(t *testing.T) {
    resolver := &fakePATResolver{ident: &PATIdentity{Sub: "usr_abc", Username: "alice", TenantID: "tnt_1", Balance: 5000}}
    var got *Principal
    h := patAuthHandler(resolver, func(w http.ResponseWriter, r *http.Request) {
        got = PrincipalFromContext(r.Context())
        w.WriteHeader(http.StatusOK)
    })
    req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("{}"))
    req.Header.Set("Authorization", "Bearer fmk_realtokenvalue")
    rec := httptest.NewRecorder()
    h.ServeHTTP(rec, req)
    if rec.Code != http.StatusOK {
        t.Fatalf("code = %d, want 200", rec.Code)
    }
    if got == nil || got.PAT == nil {
        t.Fatalf("principal PAT not stamped: %+v", got)
    }
    if got.PAT.Sub != "usr_abc" || got.KeyConfig.Name != "pat:usr_abc" || got.KeyConfig.TeamID != "tnt_1" {
        t.Fatalf("unexpected principal: sub=%s key=%s team=%s", got.PAT.Sub, got.KeyConfig.Name, got.KeyConfig.TeamID)
    }
}

func Test779_PATResolverErrorFailsClosed503(t *testing.T) {
    resolver := &fakePATResolver{err: errors.New("identity unreachable")}
    h := patAuthHandler(resolver, func(w http.ResponseWriter, r *http.Request) {
        t.Fatalf("resolver failure must not authenticate")
    })
    req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("{}"))
    req.Header.Set("Authorization", "Bearer fmk_realtokenvalue")
    rec := httptest.NewRecorder()
    h.ServeHTTP(rec, req)
    if rec.Code != http.StatusServiceUnavailable {
        t.Fatalf("code = %d, want 503", rec.Code)
    }
}

func Test779_UnknownPATIsPlain401(t *testing.T) {
    resolver := &fakePATResolver{ident: nil}
    h := patAuthHandler(resolver, func(w http.ResponseWriter, r *http.Request) {
        t.Fatalf("unknown token must not authenticate")
    })
    req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("{}"))
    req.Header.Set("Authorization", "Bearer fmk_notreal")
    rec := httptest.NewRecorder()
    h.ServeHTTP(rec, req)
    if rec.Code != http.StatusUnauthorized {
        t.Fatalf("code = %d, want 401", rec.Code)
    }
}

func Test779_StaticKeyStillWinsBeforePAT(t *testing.T) {
    resolver := &fakePATResolver{}
    h := patAuthHandler(resolver, func(w http.ResponseWriter, r *http.Request) {
        w.WriteHeader(http.StatusOK)
    })
    req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("{}"))
    req.Header.Set("Authorization", "Bearer k-static")
    rec := httptest.NewRecorder()
    h.ServeHTTP(rec, req)
    if rec.Code != http.StatusOK || resolver.calls != 0 {
        t.Fatalf("static key must match without touching the resolver: code=%d calls=%d", rec.Code, resolver.calls)
    }
}

func patGateRequest(t *testing.T, h http.Handler, ident *PATIdentity) (*httptest.ResponseRecorder, *store.RequestLog) {
    t.Helper()
    req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("{}"))
    entry := &store.RequestLog{}
    req = WithRequestLogContext(req, entry)
    if ident != nil {
        req = req.WithContext(ContextWithPrincipal(req.Context(), &Principal{PAT: ident}))
    }
    rec := httptest.NewRecorder()
    h.ServeHTTP(rec, req)
    return rec, entry
}

func Test779_WhitelistPATSkipsGate(t *testing.T) {
    meter := tryquota.NewStore("")
    meter.Record("usr_wl", 10_000_000, tryquota.CallDetail{Tokens: 10_000_000}, time.Now())
    ran := false
    h := tqHandler(tqCfgSrc(true, 100000), meter, func(w http.ResponseWriter, r *http.Request) {
        ran = true
        w.WriteHeader(http.StatusOK)
    })
    rec, entry := patGateRequest(t, h, &PATIdentity{Sub: "usr_wl", Unlimited: true})
    if !ran || rec.Code != http.StatusOK {
        t.Fatalf("whitelist user must pass: ran=%v code=%d", ran, rec.Code)
    }
    if entry.TryQuotaSub != "" {
        t.Fatalf("whitelist user must not be metered, got sub %q", entry.TryQuotaSub)
    }
}

func Test779_PATMetersUnderIdentitySub(t *testing.T) {
    meter := tryquota.NewStore("")
    ran := false
    h := tqHandler(tqCfgSrc(true, 100000), meter, func(w http.ResponseWriter, r *http.Request) {
        ran = true
        w.WriteHeader(http.StatusOK)
    })
    rec, entry := patGateRequest(t, h, &PATIdentity{Sub: "usr_free"})
    if !ran || rec.Code != http.StatusOK {
        t.Fatalf("free-tier PAT must pass under budget: ran=%v code=%d", ran, rec.Code)
    }
    if entry.TryQuotaSub != "usr_free" || entry.TryQuotaPaid {
        t.Fatalf("entry sub=%q paid=%v, want usr_free false", entry.TryQuotaSub, entry.TryQuotaPaid)
    }
}

func Test779_PATPaidAdmissionPastFreeBudget(t *testing.T) {
    meter := tryquota.NewStore("")
    meter.Record("usr_paid", 100_000, tryquota.CallDetail{Tokens: 100_000}, time.Now())
    ran := false
    h := tqHandler(tqCfgSrc(true, 100000), meter, func(w http.ResponseWriter, r *http.Request) {
        ran = true
        w.WriteHeader(http.StatusOK)
    })
    rec, entry := patGateRequest(t, h, &PATIdentity{Sub: "usr_paid", Balance: 9000})
    if !ran || rec.Code != http.StatusOK {
        t.Fatalf("paid PAT with balance must pass: ran=%v code=%d body=%s", ran, rec.Code, rec.Body.String())
    }
    if !entry.TryQuotaPaid || entry.TryQuotaSub != "usr_paid" {
        t.Fatalf("entry must be stamped paid: sub=%q paid=%v", entry.TryQuotaSub, entry.TryQuotaPaid)
    }
}

func Test779_PATEmptyWallet402(t *testing.T) {
    meter := tryquota.NewStore("")
    meter.Record("usr_broke", 100_000, tryquota.CallDetail{Tokens: 100_000}, time.Now())
    h := tqHandler(tqCfgSrc(true, 100000), meter, func(w http.ResponseWriter, r *http.Request) {
        t.Fatalf("zero-balance PAT past free budget must not pass")
    })
    rec, _ := patGateRequest(t, h, &PATIdentity{Sub: "usr_broke", Balance: 0})
    if rec.Code != http.StatusPaymentRequired {
        t.Fatalf("code = %d, want 402", rec.Code)
    }
    detail, _ := tqDecodeQuota(t, rec.Body.Bytes())
    if detail != "daily free quota exhausted, top up required" {
        t.Fatalf("detail = %q", detail)
    }
}
