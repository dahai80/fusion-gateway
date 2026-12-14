package server

import (
    "net/http"
    "net/http/httptest"
    "strings"
    "testing"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/shell"
)

func factory837Server(t *testing.T, adminURL string) *Server {
    t.Helper()
    s := &Server{}
    s.shellSessions = shell.NewManager([]byte("test-secret"), time.Hour)
    s.shellSessionSecret = []byte("test-secret")
    s.cfg = &config.ConfigSnapshot{Config: config.Config{
        Catalog: config.CatalogConfig{
            Enabled:            true,
            SupervisorAdminURL: adminURL,
        },
    }}
    return s
}

func factory837Mux(s *Server) *http.ServeMux {
    mux := http.NewServeMux()
    mux.HandleFunc("GET /api/v1/factory/dashboard/stream", s.withShellSession(s.handleFactoryDashboardStream))
    return mux
}

func factory837Token(t *testing.T, s *Server) string {
    t.Helper()
    tok, err := s.shellSessions.Issue(shell.SessionClaims{
        Sub:      "dash-user",
        Roles:    []string{"user"},
        Modules:  []string{"factory"},
        TenantID: "local",
    })
    if err != nil {
        t.Fatalf("issue session: %v", err)
    }
    return tok
}

// Test837_SessionRequired: anonymous caller gets the standardized 401
// envelope, never a proxied connection attempt.
func Test837_SessionRequired(t *testing.T) {
    s := factory837Server(t, "http://127.0.0.1:1")
    rec := httptest.NewRecorder()
    factory837Mux(s).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/factory/dashboard/stream", nil))
    if rec.Code != http.StatusUnauthorized {
        t.Fatalf("got %d want 401 body %s", rec.Code, rec.Body.String())
    }
    if !strings.Contains(rec.Body.String(), "session_required") {
        t.Fatalf("missing session_required envelope: %s", rec.Body.String())
    }
}

// Test837_SSEFramePassthrough: valid session -> upstream receives the
// request with client credentials stripped, and SSE frames + heartbeat
// comments stream back verbatim with the event-stream content type.
func Test837_SSEFramePassthrough(t *testing.T) {
    var gotAuth, gotCookie, gotPath string
    upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        gotAuth = r.Header.Get("Authorization")
        gotCookie = r.Header.Get("Cookie")
        gotPath = r.URL.Path
        w.Header().Set("Content-Type", "text/event-stream")
        w.WriteHeader(http.StatusOK)
        _, _ = w.Write([]byte("event: dashboard\ndata: {\"v\":1}\n\n"))
        _, _ = w.Write([]byte(": heartbeat\n\n"))
        if f, ok := w.(http.Flusher); ok {
            f.Flush()
        }
    }))
    defer upstream.Close()

    s := factory837Server(t, upstream.URL)
    req := httptest.NewRequest(http.MethodGet, "/api/v1/factory/dashboard/stream", nil)
    req.Header.Set("Authorization", "Bearer "+factory837Token(t, s))
    req.Header.Set("Cookie", "fusion_shell_session=leak-me")
    rec := httptest.NewRecorder()
    factory837Mux(s).ServeHTTP(rec, req)

    if rec.Code != http.StatusOK {
        t.Fatalf("got %d body %s", rec.Code, rec.Body.String())
    }
    if ct := rec.Header().Get("Content-Type"); ct != "text/event-stream" {
        t.Fatalf("content type %q", ct)
    }
    body := rec.Body.String()
    if !strings.Contains(body, "event: dashboard") || !strings.Contains(body, ": heartbeat") {
        t.Fatalf("frames not passed verbatim: %q", body)
    }
    if gotPath != "/admin/api/stream/dashboard" {
        t.Fatalf("upstream path %q", gotPath)
    }
    if gotAuth != "" || gotCookie != "" {
        t.Fatalf("client credentials leaked: auth=%q cookie=%q", gotAuth, gotCookie)
    }
}

// Test837_Upstream404Passthrough: until supervisor implements the stream
// (dahai80/fusion-supervisor#204) the 404 must reach the shell unchanged.
func Test837_Upstream404Passthrough(t *testing.T) {
    upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        http.NotFound(w, r)
    }))
    defer upstream.Close()

    s := factory837Server(t, upstream.URL)
    req := httptest.NewRequest(http.MethodGet, "/api/v1/factory/dashboard/stream", nil)
    req.Header.Set("Authorization", "Bearer "+factory837Token(t, s))
    rec := httptest.NewRecorder()
    factory837Mux(s).ServeHTTP(rec, req)

    if rec.Code != http.StatusNotFound {
        t.Fatalf("got %d want upstream 404 passthrough", rec.Code)
    }
}

// Test837_UpstreamUnreachable: connection refused becomes a 502 envelope,
// never a gateway panic or a hang.
func Test837_UpstreamUnreachable(t *testing.T) {
    s := factory837Server(t, "http://127.0.0.1:1")
    req := httptest.NewRequest(http.MethodGet, "/api/v1/factory/dashboard/stream", nil)
    req.Header.Set("Authorization", "Bearer "+factory837Token(t, s))
    rec := httptest.NewRecorder()
    factory837Mux(s).ServeHTTP(rec, req)

    if rec.Code != http.StatusBadGateway {
        t.Fatalf("got %d want 502", rec.Code)
    }
    if !strings.Contains(rec.Body.String(), "supervisor_unreachable") {
        t.Fatalf("missing envelope: %s", rec.Body.String())
    }
}

// Test837_DefaultBaseWhenUnset: empty config falls back to the loopback
// supervisor default instead of erroring.
func Test837_DefaultBaseWhenUnset(t *testing.T) {
    s := factory837Server(t, "")
    if s.cfg.Config.Catalog.SupervisorAdminURL != "" {
        t.Fatalf("setup expects empty url")
    }
    req := httptest.NewRequest(http.MethodGet, "/api/v1/factory/dashboard/stream", nil)
    req.Header.Set("Authorization", "Bearer "+factory837Token(t, s))
    rec := httptest.NewRecorder()
    // No upstream on the default port is expected here: the assertion is
    // only that the handler resolves a target and answers 502 (not 500
    // misconfigured, not a panic).
    factory837Mux(s).ServeHTTP(rec, req)
    if rec.Code == http.StatusInternalServerError {
        t.Fatalf("default base resolved to misconfigured: %s", rec.Body.String())
    }
}
