package server

import (
    "net/http"
    "net/http/httptest"
    "testing"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/adapter"
    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/middleware"
    "github.com/fusion-gateway/fusion-gateway/internal/modelpolicy"
    "github.com/fusion-gateway/fusion-gateway/internal/shell"
)

func Test860_Middleware_SeedsTraceMetadataBeforeAuthentication(t *testing.T) {
    s := newTestServer()
    s.buildMiddlewareChain()
    handler := s.withMiddleware(func(w http.ResponseWriter, r *http.Request) {
        trace := adapter.FusionHeadersFromContext(r.Context())["X-Fusion-Trace"]
        if trace == "" || trace != r.Header.Get("X-Fusion-Trace") {
            t.Fatalf("downstream trace metadata = %q, header = %q", trace, r.Header.Get("X-Fusion-Trace"))
        }
        w.WriteHeader(http.StatusNoContent)
    })
    req := httptest.NewRequest(http.MethodGet, "/svc/fusion-office/api/v1/decks", nil)

    handler(httptest.NewRecorder(), req)
}

func Test860_AuthenticatedModelsEndpoint_PropagatesVerifiedTenantAndTrace(t *testing.T) {
    headersSeen := make(chan http.Header, 2)
    upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        headersSeen <- r.Header.Clone()
        if r.URL.Path == "/health" {
            _, _ = w.Write([]byte(`{"status":"ok","ready":true,"model_loaded":false,"loaded_models":[]}`))
            return
        }
        _, _ = w.Write([]byte(`{"data":[{"id":"model-a","object":"model"}]}`))
    }))
    defer upstream.Close()
    s := newTestServer()
    s.cfg.Config.Auth.Enabled = true
    s.cfg.Config.Auth.Passthrough = false
    s.cfg.Config.Auth.APIKeys = []config.AuthKeyConfig{{Key: "models-key", Name: "models-key", TeamID: "tenant-models"}}
    backend := config.BackendConfig{Type: "fusion-mlx", BaseURL: upstream.URL, Enabled: true}
    s.pool.Register("fusion-mlx", adapter.NewFusionMLXProvider(backend, config.RoutingConfig{}), backend)
    s.buildMiddlewareChain()
    req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
    req.Header.Set("Authorization", "Bearer models-key")
    req.Header.Set("X-Tenant-Id", "tenant-forged")
    req.Header.Set("X-Fusion-Trace", "trace-models-entry")
    rec := httptest.NewRecorder()

    s.withMiddleware(s.handleModels)(rec, req)

    if rec.Code != http.StatusOK {
        t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
    }
    for range 2 {
        headers := <-headersSeen
        if got := headers.Get("X-Tenant-Id"); got != "tenant-models" {
            t.Errorf("X-Tenant-Id = %q, want tenant-models", got)
        }
        if got := headers.Get("X-Fusion-Trace"); got != "trace-models-entry" {
            t.Errorf("X-Fusion-Trace = %q, want trace-models-entry", got)
        }
    }
}

func Test860_ServiceProxy_VerifiedTenantOverridesForgedHeaders(t *testing.T) {
    var captured http.Header
    upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        captured = r.Header.Clone()
        w.WriteHeader(http.StatusNoContent)
    }))
    defer upstream.Close()
    _, mux := serviceProxyMux(map[string]config.ServiceRouteConfig{
        "fusion-office": {URL: upstream.URL},
    })
    req := httptest.NewRequest(http.MethodPost, "/svc/fusion-office/api/v1/decks", nil)
    for _, header := range []string{"X-Tenant-Id", "X-Fusion-Tenant-ID", "X-Fusion-Tenant"} {
        req.Header.Set(header, "tenant-forged")
    }
    req.Header.Set("X-Fusion-Trace", "trace-service")
    ctx := adapter.WithTenant(req.Context(), "tenant-office")
    rec := httptest.NewRecorder()

    mux.ServeHTTP(rec, req.WithContext(ctx))

    if rec.Code != http.StatusNoContent {
        t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
    }
    for _, header := range []string{"X-Tenant-Id", "X-Fusion-Tenant-ID", "X-Fusion-Tenant"} {
        if got := captured.Get(header); got != "tenant-office" {
            t.Errorf("%s = %q, want tenant-office", header, got)
        }
    }
    if got := captured.Get("X-Fusion-Trace"); got != "trace-service" {
        t.Errorf("trace = %q, want trace-service", got)
    }
}

func Test860_ServiceProxy_MissingTenantStripsForgedHeaders(t *testing.T) {
    var captured http.Header
    upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        captured = r.Header.Clone()
        w.WriteHeader(http.StatusNoContent)
    }))
    defer upstream.Close()
    _, mux := serviceProxyMux(map[string]config.ServiceRouteConfig{
        "fusion-harness": {URL: upstream.URL},
    })
    req := httptest.NewRequest(http.MethodPost, "/svc/fusion-harness/v1/run", nil)
    for _, header := range []string{"X-Tenant-Id", "X-Fusion-Tenant-ID", "X-Fusion-Tenant"} {
        req.Header.Set(header, "tenant-forged")
    }
    rec := httptest.NewRecorder()

    mux.ServeHTTP(rec, req)

    for _, header := range []string{"X-Tenant-Id", "X-Fusion-Tenant-ID", "X-Fusion-Tenant"} {
        if got := captured.Get(header); got != "" {
            t.Errorf("%s = %q, want stripped", header, got)
        }
    }
}

func Test860_ShellModuleProxy_VerifiedTenantAndServiceKeyUnknown(t *testing.T) {
    var captured []http.Header
    upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        captured = append(captured, r.Header.Clone())
        w.WriteHeader(http.StatusNoContent)
    }))
    defer upstream.Close()
    s := newShellTestServer(t, false)
    s.cfg.Config.Shell.Session.Tenant = "tenant-shell"
    s.cfg.Config.Shell.Modules["fusion-mlx"] = config.ShellModuleConfig{Upstream: upstream.URL, APIKey: "module-key"}
    s.setupShell()
    _, login := loginShell(t, s, "alice", "alicepw")
    token := login["token"].(string)
    serviceKey := selfHealRegister(t, s, "fusion-mlx")

    for i, test := range []struct {
        credential string
        wantTenant string
    }{
        {credential: token, wantTenant: "tenant-shell"},
        {credential: serviceKey},
    } {
        req := httptest.NewRequest(http.MethodPost, "/shell/fusion-mlx/api/runs", nil)
        req.Header.Set("Authorization", "Bearer "+test.credential)
        req.Header.Set("X-Fusion-Trace", "trace-shell")
        for _, header := range []string{"X-Tenant-Id", "X-Fusion-Tenant-ID", "X-Fusion-Tenant"} {
            req.Header.Set(header, "tenant-forged")
        }
        rec := httptest.NewRecorder()
        s.withShellProxyAuth(s.shellProxy.ServeHTTP)(rec, req)
        if rec.Code != http.StatusNoContent {
            t.Fatalf("call %d status = %d body=%s", i+1, rec.Code, rec.Body.String())
        }
        headers := captured[i]
        for _, header := range []string{"X-Tenant-Id", "X-Fusion-Tenant-ID", "X-Fusion-Tenant"} {
            if got := headers.Get(header); got != test.wantTenant {
                t.Errorf("call %d %s = %q, want %q", i+1, header, got, test.wantTenant)
            }
        }
        if got := headers.Get("X-Fusion-Trace"); got != "trace-shell" {
            t.Errorf("call %d trace = %q, want trace-shell", i+1, got)
        }
    }
}

func Test860_MiddlewareStripsForgedTenantBeforeAuth(t *testing.T) {
    for _, test := range []struct {
        name       string
        key        config.AuthKeyConfig
        wantTenant string
    }{
        {name: "verified_key", key: config.AuthKeyConfig{Key: "tenant-key", Name: "tenant-key", TeamID: "tenant-verified"}, wantTenant: "tenant-verified"},
        {name: "legacy_key", key: config.AuthKeyConfig{Key: "legacy-key", Name: "legacy-key"}},
    } {
        t.Run(test.name, func(t *testing.T) {
            s := newTestServer()
            s.cfg.Config.Auth.Enabled = true
            s.cfg.Config.Auth.Passthrough = false
            s.cfg.Config.Auth.APIKeys = []config.AuthKeyConfig{test.key}
            s.buildMiddlewareChain()

            handler := s.withMiddleware(func(w http.ResponseWriter, r *http.Request) {
                for _, header := range []string{"X-Tenant-Id", "X-Fusion-Tenant-ID", "X-Fusion-Tenant"} {
                    if got := r.Header.Get(header); got != "" {
                        t.Errorf("%s reached authenticated handler as %q", header, got)
                    }
                }
                if got := adapter.TenantFromContext(r.Context()); got != test.wantTenant {
                    t.Errorf("verified tenant = %q, want %q", got, test.wantTenant)
                }
                w.WriteHeader(http.StatusNoContent)
            })
            req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
            req.Header.Set("Authorization", "Bearer "+test.key.Key)
            for _, header := range []string{"X-Tenant-Id", "X-Fusion-Tenant-ID", "X-Fusion-Tenant"} {
                req.Header.Set(header, "tenant-forged")
            }
            rec := httptest.NewRecorder()

            handler(rec, req)

            if rec.Code != http.StatusNoContent {
                t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
            }
        })
    }
}

func Test860_MiddlewareMasterKeyCannotForgeTenant(t *testing.T) {
    s := newTestServer()
    s.cfg.Config.Auth.Enabled = true
    s.cfg.Config.Auth.Passthrough = false
    s.cfg.Config.Auth.MasterKey = "master-key"
    s.buildMiddlewareChain()

    handler := s.withMiddleware(func(w http.ResponseWriter, r *http.Request) {
        if got := adapter.TenantFromContext(r.Context()); got != "" {
            t.Errorf("master key acquired tenant %q", got)
        }
        w.WriteHeader(http.StatusNoContent)
    })
    req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
    req.Header.Set("Authorization", "Bearer master-key")
    req.Header.Set("X-Tenant-Id", "tenant-forged")
    rec := httptest.NewRecorder()

    handler(rec, req)

    if rec.Code != http.StatusNoContent {
        t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
    }
}

func Test860_LinkTicketPropagatesVerifiedTenant(t *testing.T) {
    s := linkTestServer(t, true)
    ticket, err := shell.MintLinkTicket(s.shellSessionSecret, shell.LinkTicketClaims{
        Kind: shell.LinkTicketKind, Sub: "fusion-link", Tenant: "tenant-link",
        TaskID: "task-860", Modules: []string{"cowork"}, Exp: time.Now().Add(time.Minute).Unix(),
    })
    if err != nil {
        t.Fatal(err)
    }
    req := httptest.NewRequest(http.MethodGet, "/api/v1/shell/me", nil)
    req.RemoteAddr = "127.0.0.1:48600"
    req.Header.Set("Authorization", "Bearer "+ticket)
    for _, header := range []string{"X-Tenant-Id", "X-Fusion-Tenant-ID", "X-Fusion-Tenant"} {
        req.Header.Set(header, "tenant-forged")
    }
    rec := httptest.NewRecorder()

    s.withShellSession(func(w http.ResponseWriter, r *http.Request) {
        if got := adapter.TenantFromContext(r.Context()); got != "tenant-link" {
            t.Errorf("link provider tenant = %q, want tenant-link", got)
        }
        for _, header := range []string{"X-Tenant-Id", "X-Fusion-Tenant-ID", "X-Fusion-Tenant"} {
            if got := r.Header.Get(header); got != "" {
                t.Errorf("%s reached link handler as %q", header, got)
            }
        }
        w.WriteHeader(http.StatusNoContent)
    })(rec, req)

    if rec.Code != http.StatusNoContent {
        t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
    }
}

func Test860_CrossTenantModelPolicyCannotAuthorizeForeignModel(t *testing.T) {
    s := modelPolicyTestServer(t)
    admin := adminPrincipal()
    for tenant, allowed := range map[string]string{"tenant-a": "mlx/a-only", "tenant-b": "mlx/b-only"} {
        w := modelPolicyRequest(s, http.MethodPut, "/v1/model-policy", tenant, admin, modelpolicy.Policy{UserAllowlist: []string{allowed}})
        if w.Code != http.StatusOK {
            t.Fatalf("put %s policy = %d", tenant, w.Code)
        }
    }
    user := &middleware.Principal{Role: middleware.RoleViewer, KeyConfig: &config.AuthKeyConfig{Name: "user-860"}}
    w := modelPolicyRequest(s, http.MethodPut, "/v1/model-preference", "tenant-b", user, modelPreferenceRequest{Module: "fusion-doc", Model: "mlx/a-only"})

    if w.Code != http.StatusForbidden {
        t.Fatalf("tenant B using tenant A allowlisted model = %d, want 403", w.Code)
    }
}

func Test860_ShellSessionPropagatesVerifiedTenant(t *testing.T) {
    s := newShellTestServer(t, false)
    s.cfg.Config.Shell.Session.Tenant = "tenant-shell"
    _, login := loginShell(t, s, "admin", "s3cret")
    token := login["token"].(string)
    req := httptest.NewRequest(http.MethodPost, "/api/v1/shell/chat/completions", nil)
    req.Header.Set("Authorization", "Bearer "+token)
    rec := httptest.NewRecorder()

    s.withShellSession(func(w http.ResponseWriter, r *http.Request) {
        if got := adapter.TenantFromContext(r.Context()); got != "tenant-shell" {
            t.Errorf("shell provider tenant = %q, want tenant-shell", got)
        }
        w.WriteHeader(http.StatusNoContent)
    })(rec, req)

    if rec.Code != http.StatusNoContent {
        t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
    }
}
