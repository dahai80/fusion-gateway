package server

import (
    "log/slog"
    "net/http"
    "net/http/httputil"
    "net/url"
    "strings"
)

// factoryDashboardStreamPath is the fusion-supervisor admin face endpoint
// backing the shell factory dashboard (MemoryLeaseMonitor / AdapterEvalCard
// / QuoteCalibrationCard). Until supervisor implements it (dahai80/
// fusion-supervisor#204) the proxy passes the upstream 404 through and the
// shell degrades honestly.
const factoryDashboardStreamPath = "/admin/api/stream/dashboard"

func (s *Server) factoryDashboardSupervisorBase() string {
    snap := s.snapshot()
    if snap != nil && snap.Config.Catalog.SupervisorAdminURL != "" {
        return strings.TrimRight(snap.Config.Catalog.SupervisorAdminURL, "/")
    }
    return "http://127.0.0.1:9100"
}

// handleFactoryDashboardStream (#837): shell-session-authenticated SSE
// proxy to fusion-supervisor GET /admin/api/stream/dashboard. Preserves
// text/event-stream framing and heartbeats verbatim (FlushInterval -1 =
// immediate flush per write). Client session credentials (Authorization,
// Cookie) are stripped before forwarding — the supervisor admin face is
// loopback-trust and must never see gateway session tokens.
func (s *Server) handleFactoryDashboardStream(w http.ResponseWriter, r *http.Request) {
    base := s.factoryDashboardSupervisorBase()
    target, err := url.Parse(base)
    if err != nil {
        slog.Error("factory dashboard proxy: bad supervisor admin url", "url", base, "error", err)
        shellProxyError(w, http.StatusInternalServerError, "proxy_misconfigured")
        return
    }
    proxy := &httputil.ReverseProxy{
        FlushInterval: -1, // immediate flush: SSE frames and heartbeat comments
        Director: func(req *http.Request) {
            req.URL.Scheme = target.Scheme
            req.URL.Host = target.Host
            req.URL.Path = factoryDashboardStreamPath
            req.Host = target.Host
            // Strip client session material; the gateway identity plane
            // does not bridge into the supervisor admin face.
            req.Header.Del("Authorization")
            req.Header.Del("Cookie")
            req.Header.Del("X-Fusion-Key-State")
        },
        ErrorHandler: func(w http.ResponseWriter, r *http.Request, perr error) {
            slog.Warn("factory dashboard proxy upstream error",
                "upstream", base, "error", perr)
            shellProxyError(w, http.StatusBadGateway, "supervisor_unreachable")
        },
    }
    slog.Debug("factory dashboard stream forwarding", "remote", r.RemoteAddr)
    proxy.ServeHTTP(w, r)
}

// shellProxyError writes the standardized shell error envelope so the
// shell host renders the degradation instead of a raw text error.
func shellProxyError(w http.ResponseWriter, status int, code string) {
    writeJSON(w, status, map[string]interface{}{
        "error":   code,
        "message": "factory dashboard stream unavailable",
    })
}
