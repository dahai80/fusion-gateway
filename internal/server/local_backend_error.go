package server

import (
    "fmt"
    "log/slog"
    "net/http"
    "os"
    "sync"
)

var (
    nodeHostnameOnce sync.Once
    nodeHostname     string
)

// localBackendUnavailableBody is the 503 body for a LocalBackend route
// decision when no fusion-mlx provider is configured on the node that
// received the request.
//
// #759: httpx (trust_env) honors the macOS system proxy and does not apply
// the loopback bypass list, so a 127.0.0.1-bound request can be delivered by
// the proxy's exit node to a DIFFERENT node's gateway. That node returns
// this exact 503, which looks identical to a local failure. Embedding the
// hostname makes the cross-node delivery self-diagnosing.
func localBackendUnavailableBody() string {
    nodeHostnameOnce.Do(func() {
        h, err := os.Hostname()
        if err != nil || h == "" {
            h = "unknown"
        }
        nodeHostname = h
    })
    return fmt.Sprintf(`{"error":{"message":"Local backend not available: this node (%s) has no fusion-mlx backend configured. If you expected the gateway on this machine, check the client proxy settings — system proxies can deliver 127.0.0.1 traffic to a remote node; set NO_PROXY=127.0.0.1,localhost","type":"server_error"}}`, nodeHostname)
}

// warnLocalBackendUnavailable logs the #759 diagnostic signal so operators
// can correlate an unexpected 503 with proxy-routed traffic from a remote
// client instead of a local pool regression.
func warnLocalBackendUnavailable(r *http.Request, model string) {
    slog.Warn("local backend unavailable: request reached a node without a fusion-mlx backend (possible proxy loopback interception, #759)",
        "remote", r.RemoteAddr,
        "path", r.URL.Path,
        "model", model,
    )
}
