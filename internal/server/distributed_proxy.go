package server

// distributed_proxy.go — #772: the opt-in engine-to-engine activation-transfer
// proxy for pipeline-parallel (PP) clusters. PP engines exchange b64 hidden
// states over /distributed/pipeline_step and /distributed/decode_step
// (fusion-mlx#1827 part 2), but engines are loopback-only by design
// (fusion-mlx#1492 — they execute arbitrary local models and must never bind
// a non-loopback interface). This file gives a PP cluster a first-class
// network route through the gateway instead of one ssh tunnel per node pair:
//
//	POST /gw/distributed/{peer}/{rest}  →  {peer.base_url}/distributed/{rest}
//
// Security contract:
//   - Allowlist-only: routes mount exclusively for peers listed in
//     distributed.peers; empty list = nothing registered (pre-#772 behavior).
//   - Surface pin: only the peer's /distributed/* upstream paths are
//     reachable — the mount prefix is translated to a fixed upstream
//     /distributed/ prefix; traversal segments ("..") are refused.
//   - Gateway auth is the front door: the mount goes through withMiddleware
//     (client keys), the same as /v1/*.
//   - The peer credential is gateway-held: api_key_ref names an env var and
//     is attached server-side; a missing env var fails closed with 503
//     rather than forwarding unauthenticated.

import (
    "bytes"
    "context"
    "io"
    "log/slog"
    "net/http"
    "net/http/httputil"
    "net/url"
    "os"
    "strings"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/adapter"
    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/httpx"
    "github.com/fusion-gateway/fusion-gateway/internal/shell"
)

// distributedMount is the client-facing route prefix for the #772 proxy.
const distributedMount = "/gw/distributed/"

// distributedUpstreamPrefix is the ONLY upstream surface the proxy exposes
// per peer: the engine's /distributed/* activation-transfer endpoints.
const distributedUpstreamPrefix = "/distributed/"

// registerDistributedRoutes mounts /gw/distributed/{peer}/ for every
// allowlisted peer (#772). No peers = no routes (fail-closed default).
// ServeMux cannot unregister, so a reload that changes the peer table can
// never take effect live — callers log the restart-required hint via
// distributedPeersChanged (#623 pattern).
func (s *Server) registerDistributedRoutes(mux *http.ServeMux) {
    d := s.cfg.Config.Distributed
    if len(d.Peers) == 0 {
        return
    }
    for _, peer := range d.Peers {
        peer := peer
        target, err := url.Parse(peer.BaseURL)
        if err != nil || target.Scheme == "" || target.Host == "" {
            // validateDistributed rejects these at load; guard anyway so a
            // hot-reloaded snapshot can never mount a broken director.
            slog.Error("distributed peer skipped: invalid base_url", "peer", peer.Name, "base_url", peer.BaseURL)
            continue
        }
        mux.HandleFunc(distributedMount+peer.Name+"/", s.withMiddleware(s.handleDistributedPeer(peer, target)))
        slog.Info("distributed peer route registered",
            "peer", peer.Name,
            "mount", distributedMount+peer.Name+"/",
            "upstream", peer.BaseURL+strings.TrimSuffix(distributedUpstreamPrefix, "/")+"/*",
            "max_body_bytes", s.cfg.Config.Distributed.MaxBodyBytes,
        )
    }
}

// handleDistributedPeer proxies one allowlisted peer: {mount}/{rest} maps to
// {base_url}/distributed/{rest}. The gateway's own auth ran upstream in the
// middleware chain; here the peer credential is attached server-side and the
// caller's Authorization is never forwarded (client keys must not leak to
// engines).
func (s *Server) handleDistributedPeer(peer config.DistributedPeerConfig, target *url.URL) http.HandlerFunc {
    proxy := httputil.NewSingleHostReverseProxy(target)
    // Bound the upstream by the #772 timeout: a PP step is per-layer compute
    // + transfer; a hung engine must not wedge the gateway connection past
    // the operator-visible bound.
    proxy.Transport = &boundedTransport{
        rt:  httpx.TransportForBackend(config.BackendConfig{BaseURL: peer.BaseURL, Enabled: true}),
        tos: s.cfg.Config.Distributed.Timeout,
    }
    // A dead/unreachable peer gets the structured A5 degradation envelope
    // (retryable), never a bare 502 with a raw proxy error.
    proxy.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
        slog.Warn("distributed proxy upstream error", "peer", peer.Name, "path", r.URL.Path, "error", err)
        shell.WriteEnvelope(w, http.StatusServiceUnavailable, "upstream_unavailable",
            "distributed peer '"+peer.Name+"' is unreachable; retry shortly", peer.Name, true)
    }
    origDirector := proxy.Director
    proxy.Director = func(req *http.Request) {
        origDirector(req)
        // Surface pin: rewrite {mount}/{rest} to the fixed /distributed/{rest}
        // upstream prefix. Registration guarantees the mount prefix, but the
        // guard keeps the invariant local and auditable.
        rest := strings.TrimPrefix(req.URL.Path, distributedMount+peer.Name)
        req.URL.Path = distributedUpstreamPrefix + strings.TrimPrefix(rest, "/")
        req.Host = target.Host
        // Peer credential, resolved per-request from the env var named by
        // api_key_ref (hot-reload friendly, same convention as token-file
        // secrets). The caller's Authorization is dropped — client keys must
        // never reach engines.
        req.Header.Del("Authorization")
        if peer.APIKeyRef != "" {
            if key := os.Getenv(peer.APIKeyRef); key != "" {
                req.Header.Set("Authorization", "Bearer "+key)
            }
        }
        // Client-side routing metadata never reaches engines.
        req.Header.Del("X-Fusion-Route")
        req.Header.Del("X-Fusion-Source")
        adapter.InjectFusionHeaders(req.Context(), req)
        req.Header.Del("X-Fusion-Route")
        req.Header.Del("X-Fusion-Source")
    }
    return func(w http.ResponseWriter, r *http.Request) {
        rest := strings.TrimPrefix(r.URL.Path, distributedMount+peer.Name)
        if rest == "" || rest == "/" || strings.Contains(rest, "..") {
            shell.WriteEnvelope(w, http.StatusBadRequest, "bad_path",
                "distributed proxy path must name an engine /distributed/ endpoint", peer.Name, false)
            return
        }
        // Refuse the request before dialing when the peer credential is
        // configured but unresolvable — forwarding unauthenticated would
        // either 401 at the engine or, worse, succeed against a keyless one.
        if peer.APIKeyRef != "" && os.Getenv(peer.APIKeyRef) == "" {
            slog.Error("distributed proxy refuses request: peer api key env missing",
                "peer", peer.Name, "api_key_ref", peer.APIKeyRef)
            shell.WriteEnvelope(w, http.StatusServiceUnavailable, "peer_key_unresolved",
                "distributed peer '"+peer.Name+"' credential env '"+peer.APIKeyRef+"' is not set", peer.Name, false)
            return
        }
        // Activation tensors are large but bounded: the distributed-specific
        // cap applies ahead of the generic 5 MiB server cap. Enforced by an
        // explicit buffered read — ReverseProxy streams and would surface a
        // MaxBytesReader trip as a generic upstream error instead of 413.
        body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, int64(s.cfg.Config.Distributed.MaxBodyBytes)+1))
        if err != nil {
            slog.Warn("distributed proxy body over cap", "peer", peer.Name,
                "cap_bytes", s.cfg.Config.Distributed.MaxBodyBytes)
            shell.WriteEnvelope(w, http.StatusRequestEntityTooLarge, "body_too_large",
                "distributed proxy request body exceeds distributed.max_body_bytes", peer.Name, false)
            return
        }
        r.Body = io.NopCloser(bytes.NewReader(body))
        r.ContentLength = int64(len(body))
        start := time.Now()
        proxy.ServeHTTP(w, r)
        slog.Debug("distributed proxy forwarded",
            "peer", peer.Name, "path", r.URL.Path, "method", r.Method,
            "body_bytes", len(body), "elapsed_ms", time.Since(start).Milliseconds())
    }
}

// boundedTransport applies a whole-request timeout on top of the shared
// TransportForBackend round-tripper (RR11 caps). ResponseHeaderTimeout alone
// is insufficient — a PP step may legitimately take tens of seconds before
// first byte.
type boundedTransport struct {
    rt  http.RoundTripper
    tos time.Duration
}

func (b *boundedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
    ctx, cancel := context.WithTimeout(req.Context(), b.tos)
    defer cancel()
    return b.rt.RoundTrip(req.WithContext(ctx))
}

// distributedPeersChanged reports whether the reloaded distributed.peers
// table differs from the boot-applied one (#772): the peer mounts register on
// the mux once at boot and ServeMux cannot unregister, so a reload that
// touches the table can never serve the new set — the operator must be told
// to restart, not acked into a green 404 (#623 pattern).
func distributedPeersChanged(old, new []config.DistributedPeerConfig) bool {
    if len(old) != len(new) {
        return true
    }
    for i := range old {
        if old[i] != new[i] {
            return true
        }
    }
    return false
}
