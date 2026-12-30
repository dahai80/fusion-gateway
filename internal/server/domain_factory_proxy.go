package server

// domain_factory_proxy.go — #949 settlement P7 consumer leg: the domain-factory
// daemon's loopback TCP control plane (JSON-RPC 2.0 over POST, numeric
// error codes, plus the stage REST surface) is registered as a gateway
// upstream at /domain-factory/* so consumers address the daemon through :11432
// instead of direct-dialing the local socket. Loopback-only stays a
// daemon-side invariant: config.Validate rejects a non-loopback base_url
// and the registration re-checks (defense in depth), so the gateway can
// never become the bypass to a remote daemon.

import (
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"

	"github.com/fusion-gateway/fusion-gateway/internal/adapter"
	"github.com/fusion-gateway/fusion-gateway/internal/config"
	"github.com/fusion-gateway/fusion-gateway/internal/httpx"
	"github.com/fusion-gateway/fusion-gateway/internal/shell"
)

const domainFactoryMount = "/domain-factory/"

// registerDomainFactoryProxy mounts /domain-factory/* when domain_factory.base_url is
// configured; unset (default) registers nothing (fail-closed, model-hub
// disable-able pattern). Auth: the standard middleware chain, mirroring the
// /v1/* and /svc/* surfaces. Body size is capped by wrapProxyBody like
// every other proxy mount.
func (s *Server) registerDomainFactoryProxy(mux *http.ServeMux) {
	cfg := s.cfg.Config.DomainFactory
	if cfg.BaseURL == "" {
		slog.Debug("domain-factory proxy disabled: domain_factory.base_url unset")
		return
	}
	if !config.IsLoopbackBaseURL(cfg.BaseURL) {
		// validate() already refuses this at load/reload; the re-check keeps
		// the route table honest if a caller bypasses validation.
		slog.Error("domain-factory proxy refused: base_url is not loopback", "base_url", cfg.BaseURL)
		return
	}
	target, err := url.Parse(cfg.BaseURL)
	if err != nil || target.Scheme == "" || target.Host == "" {
		slog.Error("domain-factory proxy disabled: invalid base_url", "base_url", cfg.BaseURL)
		return
	}

	transport := httpx.TransportForBackend(config.BackendConfig{
		Type:    "domain-factory",
		BaseURL: cfg.BaseURL,
		Timeout: cfg.Timeout,
	})
	proxy := &httputil.ReverseProxy{
		Transport: transport,
		Director: func(req *http.Request) {
			req.URL.Scheme = target.Scheme
			req.URL.Host = target.Host
			req.Host = target.Host
			req.URL.Path = strings.TrimPrefix(req.URL.Path, strings.TrimSuffix(domainFactoryMount, "/"))
			if !strings.HasPrefix(req.URL.Path, "/") {
				req.URL.Path = "/" + req.URL.Path
			}
			adapter.InjectFusionHeaders(req.Context(), req)
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, perr error) {
			slog.Warn("domain-factory proxy upstream error", "path", r.URL.Path, "error", perr)
			shell.WriteEnvelope(w, http.StatusServiceUnavailable, "upstream_unavailable",
				"domain-factory control plane is unreachable; retry shortly", "domain-factory", true)
		},
	}
	mux.HandleFunc(domainFactoryMount, s.withMiddleware(func(w http.ResponseWriter, r *http.Request) {
		r = s.wrapProxyBody(w, r)
		slog.Debug("domain-factory proxy forwarding", "path", r.URL.Path, "method", r.Method)
		proxy.ServeHTTP(w, r)
	}))
	slog.Info("domain-factory proxy route registered", "prefix", domainFactoryMount, "upstream", cfg.BaseURL)
}
