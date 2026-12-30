package adapter

import (
    "context"
    "fmt"
    "net/http"
    "strings"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
)

// AuthProbeFailure records one backend whose startup probe came back
// 401/403 — the only outcome worth a loud operator signal (issue #1008).
type AuthProbeFailure struct {
    Backend string
    Status  int
}

// ProbeBackendsAuth performs one authenticated GET /v1/models per backend
// that carries an api_key. Outcomes:
//   - 200                       -> key accepted, no failure
//   - 401/403                   -> AuthProbeFailure (key mismatch / scope)
//   - 404 or any other status   -> endpoint optional or vendor-specific, no failure
//   - transport error / timeout -> upstream not ready, NOT an auth failure
//
// Backends with an empty api_key are skipped (nothing to mismatch). The
// probe runs in the background at startup — it never blocks serving.
func ProbeBackendsAuth(ctx context.Context, backends map[string]config.BackendConfig, timeout time.Duration) []AuthProbeFailure {
    var failures []AuthProbeFailure
    for name, cfg := range backends {
        if cfg.APIKey == "" || cfg.BaseURL == "" {
            continue
        }
        status, err := probeBackendAuth(ctx, cfg, timeout)
        if err != nil {
            // Transport error: engine may still be warming up. Not auth.
            continue
        }
        if status == http.StatusUnauthorized || status == http.StatusForbidden {
            failures = append(failures, AuthProbeFailure{Backend: name, Status: status})
        }
    }
    return failures
}

// probeBackendAuth returns the HTTP status of GET {base}/v1/models with the
// backend's Bearer key, or a transport error.
func probeBackendAuth(ctx context.Context, cfg config.BackendConfig, timeout time.Duration) (int, error) {
    base := strings.TrimRight(cfg.BaseURL, "/")
    probeCtx, cancel := context.WithTimeout(ctx, timeout)
    defer cancel()
    req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, base+"/v1/models", nil)
    if err != nil {
        return 0, fmt.Errorf("build auth probe request: %w", err)
    }
    req.Header.Set("Authorization", "Bearer "+cfg.APIKey)
    client := &http.Client{Timeout: timeout, Transport: TransportForBackend(cfg)}
    resp, err := client.Do(req)
    if err != nil {
        return 0, fmt.Errorf("auth probe transport: %w", err)
    }
    defer resp.Body.Close()
    return resp.StatusCode, nil
}
