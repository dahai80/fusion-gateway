package httpx

// N2 (audit): shared HTTP transport + bounded-reader helpers extracted from
// internal/adapter so non-adapter packages (cluster, middleware, hardware,
// router) depend on a leaf httpx package instead of reaching INTO adapter
// (the provider layer). The prior edge cluster -> adapter was a reverse
// dependency: cluster imported adapter.TransportForBackend /
// LimitResponseReader, coupling the cluster discovery layer to the provider
// layer. Moving the leaf transport/reader helpers to httpx makes both
// adapter and cluster import the same leaf — no reverse edge.
//
// Behavior is identical to the prior adapter helpers (same constants, same
// resolve logic, same logs). Only the package path changed.

import (
    "context"
    "crypto/tls"
    "fmt"
    "io"
    "log/slog"
    "net"
    "net/http"
    "net/url"
    "time"

    "golang.org/x/net/http2"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
)

// maxErrorBodyBytes caps how much of an upstream error response body we read
// into memory for surfacing in error messages. Error bodies are diagnostics
// (status text, upstream message), not model output — 1 MiB is far beyond any
// legitimate diagnostic and bounds memory when a misbehaving backend streams
// a huge body on a non-200. Mirrors the SSE line cap (maxLineSize = 1<<20).
const maxErrorBodyBytes = 1 << 20 // 1 MiB

// maxResponseBytes caps how much of a non-streaming SUCCESS response body the
// gateway reads into memory (RR9, audit P0). The success path previously used
// json.NewDecoder(resp.Body).Decode with no bound — a misbehaving or
// man-in-the-middle backend returning a 2GB 200 JSON would drive Decode to OOM
// the whole gateway process. 10 MiB matches the SSE aggregate response cap and
// is far beyond any legitimate single non-streaming LLM response. Wrap resp.Body
// with LimitResponseReader before handing it to NewDecoder/ReadAll.
const maxResponseBytes = 10 << 20 // 10 MiB

// LimitResponseReader wraps a success-path response body in a 10 MiB cap (RR9).
// Use it on every non-streaming aggregation path: json.NewDecoder(LimitResponseReader(resp.Body))
// or io.ReadAll(LimitResponseReader(resp.Body)). Streaming/SSE paths keep their
// own line+aggregate caps and must not be wrapped (wrapping would cap the stream).
func LimitResponseReader(r io.Reader) io.Reader {
    return io.LimitReader(r, maxResponseBytes)
}

// ReadErrorBody reads a capped slice of resp.Body for inclusion in an error
// message. Bounded replacement for the bare io.ReadAll(resp.Body) pattern on
// non-200 paths: an unbounded read lets a hostile or buggy upstream exhaust
// gateway memory by streaming gigabytes on an error status. The cap is
// advisory for diagnostics — truncation only loses trailing error detail,
// never a model payload. Always called on the error path where the body is
// about to be discarded anyway, so Close is the caller's responsibility.
//
// RR10 (audit P0): the read error is surfaced at Warn (not silently Debug) so
// an upstream IO fault / truncation is observable and distinguishable from a
// legitimately empty error body. The signature stays []byte (single return) to
// avoid a sweeping 25-caller refactor; observability is restored via the log
// level rather than a return-value contract change.
func ReadErrorBody(resp *http.Response) []byte {
    b, err := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
    if err != nil {
        slog.Warn("failed to read capped upstream error body (read fault, not empty body)",
            "error", err, "note", "error body unavailable; surfacing status only")
        return nil
    }
    return b
}

// TruncateForError trims a body slice for safe embedding in an error string,
// keeping the leading window that usually holds the upstream's own error
// message. Kept separate from ReadErrorBody so callers that already hold a
// slice (e.g. a partially-read buffer) can still bound it.
func TruncateForError(b []byte) string {
    const maxEmbed = 512
    if len(b) <= maxEmbed {
        return string(b)
    }
    return fmt.Sprintf("%s... (truncated %d bytes)", b[:maxEmbed], len(b)-maxEmbed)
}

// defaultMaxConnsPerHost is the active-connection cap applied to a backend
// host when BackendConfig.MaxConnsPerHost is unset (0). 16 is a deliberate
// ceiling for a single-host backend: high enough not to serialize a healthy
// burst, low enough that a single misbehaving host cannot open hundreds of
// concurrent connections and exhaust the process FD table. Per-backend
// overrides via config (max_conns_per_host) let a known-high-capacity cloud
// vendor raise this.
const defaultMaxConnsPerHost = 16

// DefaultMaxConnsPerHost re-exports defaultMaxConnsPerHost for cross-package
// test assertions (adapter transport_test.go verifies the cap applied).
const DefaultMaxConnsPerHost = defaultMaxConnsPerHost

// defaultMaxIdleConnsPerHost is the idle keep-alive pool size per host when
// BackendConfig.MaxIdleConnsPerHost is unset. 64 (vs the Go default of 2)
// avoids redialing a high-QPS local backend on every request.
const defaultMaxIdleConnsPerHost = 64

// defaultResponseHeaderTimeout is how long the transport waits for upstream
// response HEADERS after the request is fully sent, when
// BackendConfig.ResponseHeaderTimeout is unset (R5). 30s is deliberately far
// below the typical Client.Timeout (120s): a stuck upstream that accepted the
// connection but never sent headers must fail HERE, not occupy a full 120s
// slot — otherwise a handful of stuck upstreams saturates the bounded
// MaxConnsPerHost pool (16) and stalls ALL requests to that backend.
const defaultResponseHeaderTimeout = 30 * time.Second

// DefaultResponseHeaderTimeout re-exports defaultResponseHeaderTimeout for
// cross-package test assertions (adapter r5_test.go verifies the R5 timeout).
const DefaultResponseHeaderTimeout = defaultResponseHeaderTimeout

// defaultLocalResponseHeaderTimeout is the header-wait default for LOCAL
// backends (fusion-mlx over TCP loopback, UDS, or type fusion-mlx) when
// ResponseHeaderTimeout is unset (#208). Local engines compute the ENTIRE
// generation before sending response headers on non-stream calls — a 30KB
// prompt can legitimately take minutes in prefill+decode before the first
// header byte. A 30s header timeout there misreads a healthy long generation
// as a stuck upstream, kills the request, and (pre-#208) re-sends the whole
// prompt on retry — amplifying load for a guaranteed failure. 300s matches
// the typical local backend Client.Timeout (config: backends.*.timeout 300s).
// Cloud backends keep the 30s stuck-upstream fast-fail: their headers arrive
// before the first token even when TTFB is long (SSE headers precede data).
const defaultLocalResponseHeaderTimeout = 300 * time.Second

// DefaultLocalResponseHeaderTimeout re-exports the local default for
// cross-package test assertions (httpx transport_test.go, #208).
const DefaultLocalResponseHeaderTimeout = defaultLocalResponseHeaderTimeout

// defaultHTTP2ReadIdleTimeout (#386): how long a pooled HTTP/2 connection may
// sit idle before the transport sends a PING health check. Without it the Go
// h2 transport multiplexes every new request onto a wedged conn and waits out
// the full ResponseHeaderTimeout — a half-dead upstream node behind an LB
// poisoned every subsequent request for 17+ minutes until a gateway restart
// dropped the pooled conn, while fresh connections landed on healthy nodes.
// 30s detects the wedge within one header-timeout window; the PING is
// invisible to a healthy peer.
const defaultHTTP2ReadIdleTimeout = 30 * time.Second

// DefaultHTTP2ReadIdleTimeout re-exports defaultHTTP2ReadIdleTimeout for
// cross-package test assertions (httpx transport_h2_test.go, #386).
const DefaultHTTP2ReadIdleTimeout = defaultHTTP2ReadIdleTimeout

// defaultHTTP2PingTimeout (#386): how long the transport waits for the PING
// reply before declaring the h2 connection dead and closing it. 15s is well
// under ResponseHeaderTimeout and generous for any healthy WAN round trip.
const defaultHTTP2PingTimeout = 15 * time.Second

// DefaultHTTP2PingTimeout re-exports defaultHTTP2PingTimeout for cross-package
// test assertions (httpx transport_h2_test.go, #386).
const DefaultHTTP2PingTimeout = defaultHTTP2PingTimeout

// IsLocalBackendConfig reports whether a backend is local: a UDS dial
// (SocketPath), the fusion-mlx provider type, or a loopback base_url host.
// Type alone is insufficient — a fusion-mlx instance may be registered as
// openai-compatible (e.g. to gain the Images passthrough), so the loopback
// check catches 127.0.0.1/localhost/::1 base URLs regardless of type (#208).
// Exported so adapter/pool.go can apply the same local-ness predicate when
// classifying providers (IsLocalProvider / cloud-tracking wrap).
func IsLocalBackendConfig(cfg config.BackendConfig) bool {
    if cfg.SocketPath != "" {
        return true
    }
    if cfg.Type == "fusion-mlx" {
        return true
    }
    u, err := url.Parse(cfg.BaseURL)
    if err != nil || u.Hostname() == "" {
        return false
    }
    host := u.Hostname()
    return host == "localhost" || host == "127.0.0.1" || host == "::1" || host == "[::1]"
}

// defaultDialTimeout caps the TCP/UDS dial. R5: the prior TCP transport cloned
// DefaultTransport (which carries a 30s DialContext) but the UDS transport had
// no dial timeout at all — a dead socket could hang the dial indefinitely. 10s
// is long enough for any healthy intranet/cloud dial, short enough to fail fast.
const defaultDialTimeout = 10 * time.Second

// defaultTLSHandshakeTimeout caps the TLS handshake (R5). The prior TCP
// transport inherited DefaultTransport's 10s, but the UDS transport had none.
// Applied uniformly now.
const defaultTLSHandshakeTimeout = 10 * time.Second

func resolveResponseHeaderTimeout(cfg config.BackendConfig) time.Duration {
    if cfg.ResponseHeaderTimeout > 0 {
        return cfg.ResponseHeaderTimeout
    }
    // #208: local backends default to a long header wait — local engines send
    // response headers only after the full generation completes on non-stream
    // calls. Bounded by the backend's overall Timeout when that is shorter,
    // so the header wait never outlives the client's own deadline.
    if IsLocalBackendConfig(cfg) {
        local := defaultLocalResponseHeaderTimeout
        if cfg.Timeout > 0 && cfg.Timeout < local {
            local = cfg.Timeout
        }
        return local
    }
    return defaultResponseHeaderTimeout
}

// ResolveResponseHeaderTimeout re-exports resolveResponseHeaderTimeout for
// callers outside httpx (GW-007: stream transport clones must carry the same
// factory-resolved header timeout as the non-stream half, not the overall
// backend timeout).
func ResolveResponseHeaderTimeout(cfg config.BackendConfig) time.Duration {
    return resolveResponseHeaderTimeout(cfg)
}

// resolveMaxConnsPerHost returns the configured cap or the safe default,
// logging when the default is applied so an operator can see the effective FD
// bound per host. A negative config value is treated as "no explicit cap" (the
// caller still applies the default) rather than panicking.
func resolveMaxConnsPerHost(cfg config.BackendConfig) int {
    if cfg.MaxConnsPerHost > 0 {
        return cfg.MaxConnsPerHost
    }
    slog.Info("transport: applying default max_conns_per_host",
        "backend", cfg.BaseURL, "default", defaultMaxConnsPerHost,
        "note", "set max_conns_per_host in config to override")
    return defaultMaxConnsPerHost
}

func resolveMaxIdleConnsPerHost(cfg config.BackendConfig) int {
    if cfg.MaxIdleConnsPerHost > 0 {
        return cfg.MaxIdleConnsPerHost
    }
    return defaultMaxIdleConnsPerHost
}

// TransportForBackend builds an http.RoundTripper tuned for a backend.
//
// When BackendConfig.SocketPath is set, the transport dials a Unix Domain
// Socket instead of TCP — this is the outbound UDS path that lets the gateway
// talk to a local backend (e.g. fusion-mlx launched with --host unix:/path)
// without crossing the TCP stack. base_url is then a dummy host
// (convention: http://unix/); the dialer ignores it and connects to the socket.
//
// When SocketPath is empty, a cloned DefaultTransport is returned. Either way
// the pool is tuned for the local hot path: MaxIdleConns 100,
// MaxIdleConnsPerHost (default 64; the Go default of 2 starves a high-QPS
// local backend and forces redials), IdleConnTimeout 90s.
//
// RR11 (audit P2): MaxConnsPerHost is now always set (default 16 when unset in
// config). The prior code left Go's default of 0 = unlimited active
// connections to a single host — a concurrent burst opened hundreds of
// simultaneous connections and exhausted the process FD table, taking down
// accept/log/other-backend FDs alongside the offending host. This is the single
// hard gate on per-host connection growth. Every cloud/local provider MUST
// route its *http.Client through this factory; bare &http.Client{Timeout} is
// forbidden (it inherits http.DefaultTransport which has no MaxConnsPerHost).
func TransportForBackend(cfg config.BackendConfig) http.RoundTripper {
    rt, _ := transportForBackend(cfg)
    return rt
}

// transportForBackend is TransportForBackend plus the internal HTTP/2
// transport when one was configured (nil for force_http1 backends and UDS).
// x/net ConfigureTransports errors on a second call for the same transport
// ("protocol https already registered"), so tests cannot read the h2 settings
// back through the returned RoundTripper — the factory hands them out here
// instead. Same-package tests only.
func transportForBackend(cfg config.BackendConfig) (http.RoundTripper, *http2.Transport) {
    maxConns := resolveMaxConnsPerHost(cfg)
    maxIdle := resolveMaxIdleConnsPerHost(cfg)
    respHeaderTimeout := resolveResponseHeaderTimeout(cfg)

    if cfg.SocketPath == "" {
        t, ok := http.DefaultTransport.(*http.Transport)
        if !ok {
            slog.Warn("DefaultTransport is not *http.Transport, using fresh transport for TCP backend", "backend", cfg.BaseURL)
            t = &http.Transport{}
        }
        cloned := t.Clone()
        cloned.MaxIdleConns = 100
        cloned.MaxIdleConnsPerHost = maxIdle
        cloned.MaxConnsPerHost = maxConns
        cloned.IdleConnTimeout = 90 * time.Second
        // R5 (audit P0): bound header wait, dial, and TLS handshake so a stuck
        // upstream cannot occupy a full Client.Timeout slot and, with the bounded
        // MaxConnsPerHost pool, stall all requests to the backend. Without
        // ResponseHeaderTimeout a connected-but-silent upstream hung for 120s.
        cloned.ResponseHeaderTimeout = respHeaderTimeout
        cloned.DialContext = (&net.Dialer{Timeout: defaultDialTimeout}).DialContext
        cloned.TLSHandshakeTimeout = defaultTLSHandshakeTimeout
        // #386: pin to HTTP/1.1 on operator request — an empty (non-nil)
        // TLSNextProto map makes the transport refuse the h2 ALPN upgrade, so
        // a wedged pooled conn fails fast and re-dials instead of
        // multiplexing every request onto a dead h2 conn.
        var h2t *http2.Transport
        if cfg.ForceHTTP1 {
            cloned.ForceAttemptHTTP2 = false
            // Empty (non-nil) TLSNextProto drops the h2 conn handler, but the
            // TLS client still advertises h2 via ALPN unless the protocol list
            // is pinned — an h2-negotiated conn with no h2 handler dies with
            // "malformed HTTP response". Offer only http/1.1 so the upstream
            // negotiates HTTP/1.1 from the handshake on.
            cloned.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
            var tlsCfg *tls.Config
            if cloned.TLSClientConfig == nil {
                tlsCfg = &tls.Config{}
            } else {
                tlsCfg = cloned.TLSClientConfig.Clone()
            }
            tlsCfg.NextProtos = []string{"http/1.1"}
            cloned.TLSClientConfig = tlsCfg
            slog.Info("transport: HTTP/2 disabled for backend (force_http1)", "backend", cfg.BaseURL)
        } else if t2, err := http2.ConfigureTransports(cloned); err != nil {
            // Not fatal: the transport still works over whatever protocol
            // negotiates; only the wedged-conn health check is lost.
            slog.Warn("transport: failed to configure HTTP/2 health check for backend",
                "backend", cfg.BaseURL, "error", err)
        } else {
            t2.ReadIdleTimeout = defaultHTTP2ReadIdleTimeout
            t2.PingTimeout = defaultHTTP2PingTimeout
            h2t = t2
        }
        slog.Info("transport: TCP backend timeouts applied",
            "backend", cfg.BaseURL,
            "response_header_timeout", respHeaderTimeout.String(),
            "dial_timeout", defaultDialTimeout.String(),
            "tls_handshake_timeout", defaultTLSHandshakeTimeout.String(),
            "max_conns_per_host", maxConns,
            "max_idle_conns_per_host", maxIdle,
            "force_http1", cfg.ForceHTTP1,
        )
        return cloned, h2t
    }

    slog.Info("building UDS transport for backend",
        "socket_path", cfg.SocketPath,
        "base_url", cfg.BaseURL,
        "max_conns_per_host", maxConns,
        "max_idle_conns_per_host", maxIdle,
        "response_header_timeout", respHeaderTimeout.String(),
    )
    return &http.Transport{
        DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
            d := net.Dialer{Timeout: defaultDialTimeout}
            return d.DialContext(ctx, "unix", cfg.SocketPath)
        },
        MaxIdleConns:          100,
        MaxIdleConnsPerHost:   maxIdle,
        MaxConnsPerHost:       maxConns,
        IdleConnTimeout:       90 * time.Second,
        ResponseHeaderTimeout: respHeaderTimeout,
        TLSHandshakeTimeout:   defaultTLSHandshakeTimeout,
        ExpectContinueTimeout: 1 * time.Second,
    }, nil
}
