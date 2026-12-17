package server

import (
    "io"
    "net/http"
    "net/http/httptest"
    "strings"
    "testing"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/adapter"
    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/hardware"
    "github.com/fusion-gateway/fusion-gateway/internal/router"
    "github.com/fusion-gateway/fusion-gateway/internal/tokenizer"
)

// newTestServer772 mirrors the newTestServer770 harness: a minimal Server
// with a passthrough middleware chain, correlation disabled, and the
// distributed.* namespace set by the caller.
func newTestServer772(t *testing.T, d config.DistributedConfig) *Server {
    t.Helper()
    cfg := config.DefaultConfig()
    cfg.Distributed = d
    if cfg.Distributed.MaxBodyBytes == 0 {
        cfg.Distributed.MaxBodyBytes = 32 << 20
    }
    if cfg.Distributed.Timeout == 0 {
        cfg.Distributed.Timeout = 120 * time.Second
    }
    snap := &config.ConfigSnapshot{Config: cfg, LoadedAt: time.Now()}
    restore := config.SetGlobalSnapshotForTest(snap)
    t.Cleanup(restore)
    hwCollector := hardware.NewCollector(&cfg.Hardware)
    s := &Server{
        cfg:         snap,
        pool:        adapter.NewPool(),
        hwCollector: hwCollector,
        router:      router.NewEngine(snap, hwCollector),
        tokEngine:   tokenizer.NewEngine(&cfg.Tokenizer, ""),
        startTime:   time.Now(),
        version:     "test-ver",
        activeReqs:  newActiveRequests(),
    }
    s.middlewareChain = func(next http.Handler) http.Handler { return next }
    return s
}

// Test772_ForwardsToDistributedSurface: the mount maps
// /gw/distributed/{peer}/{rest} to {base_url}/distributed/{rest}, attaches
// the peer credential server-side from the api_key_ref env var, and never
// forwards the caller's Authorization to the engine.
func Test772_ForwardsToDistributedSurface(t *testing.T) {
    t.Setenv("FUSION_TEST_PEER_KEY", "peer-secret-1")
    var gotPath, gotAuth, gotCallerAuth, gotBody string
    upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        gotPath = r.URL.Path
        gotAuth = r.Header.Get("Authorization")
        gotCallerAuth = r.Header.Get("X-Fusion-Route")
        b, _ := io.ReadAll(r.Body)
        gotBody = string(b)
        w.WriteHeader(http.StatusOK)
        io.WriteString(w, `{"ok":true}`)
    }))
    defer upstream.Close()

    s := newTestServer772(t, config.DistributedConfig{
        Peers: []config.DistributedPeerConfig{{
            Name:      "alpha",
            BaseURL:   upstream.URL,
            APIKeyRef: "FUSION_TEST_PEER_KEY",
        }},
    })
    mux := http.NewServeMux()
    s.registerDistributedRoutes(mux)

    req := httptest.NewRequest(http.MethodPost, "/gw/distributed/alpha/pipeline_step",
        strings.NewReader(`{"layer":3}`))
    req.Header.Set("Authorization", "Bearer client-key-must-not-leak")
    req.Header.Set("X-Fusion-Route", "local")
    rec := httptest.NewRecorder()
    mux.ServeHTTP(rec, req)

    if rec.Code != http.StatusOK {
        t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
    }
    if gotPath != "/distributed/pipeline_step" {
        t.Fatalf("upstream path = %q, want /distributed/pipeline_step", gotPath)
    }
    if gotAuth != "Bearer peer-secret-1" {
        t.Fatalf("upstream Authorization = %q, want the peer credential", gotAuth)
    }
    if gotCallerAuth != "" {
        t.Fatalf("X-Fusion-Route leaked to the engine: %q", gotCallerAuth)
    }
    if gotBody != `{"layer":3}` {
        t.Fatalf("upstream body = %q, want the request body verbatim", gotBody)
    }
    if rec.Body.String() != `{"ok":true}` {
        t.Fatalf("response body = %q, want upstream passthrough", rec.Body.String())
    }
}

func Test860_DistributedPeerProxy_VerifiedTenantOverridesForgedHeaders(t *testing.T) {
    var captured http.Header
    upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        captured = r.Header.Clone()
        w.WriteHeader(http.StatusNoContent)
    }))
    defer upstream.Close()
    s := newTestServer772(t, config.DistributedConfig{
        Peers: []config.DistributedPeerConfig{{Name: "alpha", BaseURL: upstream.URL}},
    })
    mux := http.NewServeMux()
    s.registerDistributedRoutes(mux)
    req := httptest.NewRequest(http.MethodPost, "/gw/distributed/alpha/pipeline_step", strings.NewReader("{}"))
    for _, header := range []string{"X-Tenant-Id", "X-Fusion-Tenant-ID", "X-Fusion-Tenant"} {
        req.Header.Set(header, "tenant-forged")
    }
    ctx := adapter.WithTenant(req.Context(), "tenant-distributed")
    rec := httptest.NewRecorder()

    mux.ServeHTTP(rec, req.WithContext(ctx))

    for _, header := range []string{"X-Tenant-Id", "X-Fusion-Tenant-ID", "X-Fusion-Tenant"} {
        if got := captured.Get(header); got != "tenant-distributed" {
            t.Errorf("%s = %q, want tenant-distributed", header, got)
        }
    }
}

// Test772_NoPeersNoRoutes: empty distributed.peers registers nothing — the
// pre-#772 fail-closed default.
func Test772_NoPeersNoRoutes(t *testing.T) {
    s := newTestServer772(t, config.DistributedConfig{})
    mux := http.NewServeMux()
    s.registerDistributedRoutes(mux)
    req := httptest.NewRequest(http.MethodPost, "/gw/distributed/alpha/pipeline_step", strings.NewReader("{}"))
    rec := httptest.NewRecorder()
    mux.ServeHTTP(rec, req)
    if rec.Code != http.StatusNotFound {
        t.Fatalf("status = %d, want 404 (no peers = no routes)", rec.Code)
    }
}

// Test772_MissingPeerKeyFailsClosed: a configured api_key_ref whose env var
// is unset refuses the request with 503 instead of forwarding unauthenticated.
func Test772_MissingPeerKeyFailsClosed(t *testing.T) {
    upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        t.Error("upstream must not be dialed when the peer credential is unresolvable")
    }))
    defer upstream.Close()

    s := newTestServer772(t, config.DistributedConfig{
        Peers: []config.DistributedPeerConfig{{
            Name:      "alpha",
            BaseURL:   upstream.URL,
            APIKeyRef: "FUSION_TEST_PEER_KEY_ABSENT",
        }},
    })
    mux := http.NewServeMux()
    s.registerDistributedRoutes(mux)

    req := httptest.NewRequest(http.MethodPost, "/gw/distributed/alpha/pipeline_step", strings.NewReader("{}"))
    rec := httptest.NewRecorder()
    mux.ServeHTTP(rec, req)
    if rec.Code != http.StatusServiceUnavailable {
        t.Fatalf("status = %d, want 503 (fail-closed on unresolved peer key)", rec.Code)
    }
}

// Test772_TraversalAndBareMountRefused: paths outside the /distributed/*
// surface pin — a ".." segment or the bare mount without an endpoint — are
// refused with 400 without dialing the upstream.
func Test772_TraversalAndBareMountRefused(t *testing.T) {
    upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        t.Error("upstream must not be dialed for a non-/distributed surface")
    }))
    defer upstream.Close()

    s := newTestServer772(t, config.DistributedConfig{
        Peers: []config.DistributedPeerConfig{{Name: "alpha", BaseURL: upstream.URL}},
    })
    mux := http.NewServeMux()
    s.registerDistributedRoutes(mux)

    for _, path := range []string{
        "/gw/distributed/alpha/..%2fsecret",
        "/gw/distributed/alpha/foo..bar",
        "/gw/distributed/alpha/",
    } {
        req := httptest.NewRequest(http.MethodPost, path, strings.NewReader("{}"))
        rec := httptest.NewRecorder()
        mux.ServeHTTP(rec, req)
        if rec.Code != http.StatusBadRequest {
            t.Errorf("path %q: status = %d, want 400", path, rec.Code)
        }
    }
}

// Test772_BodyCapEnforced: a request body over distributed.max_body_bytes is
// rejected with 413 before/while proxying — activation tensors are large but
// bounded.
func Test772_BodyCapEnforced(t *testing.T) {
    upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        io.Copy(io.Discard, r.Body)
        w.WriteHeader(http.StatusOK)
    }))
    defer upstream.Close()

    s := newTestServer772(t, config.DistributedConfig{
        Peers:        []config.DistributedPeerConfig{{Name: "alpha", BaseURL: upstream.URL}},
        MaxBodyBytes: 16,
    })
    mux := http.NewServeMux()
    s.registerDistributedRoutes(mux)

    req := httptest.NewRequest(http.MethodPost, "/gw/distributed/alpha/pipeline_step",
        strings.NewReader(strings.Repeat("x", 64)))
    rec := httptest.NewRecorder()
    mux.ServeHTTP(rec, req)
    if rec.Code != http.StatusRequestEntityTooLarge {
        t.Fatalf("status = %d, want 413 (body over distributed.max_body_bytes)", rec.Code)
    }
}
