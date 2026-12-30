package adapter

import (
    "context"
    "net/http"
    "net/http/httptest"
    "sync/atomic"
    "testing"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
)

// #1008: one authenticated probe per backend at startup; a key mismatch is
// reported as a failure so main.go can raise a single loud ERROR instead of
// the drift surfacing as a 5k-line WARN storm later.
func TestProbeBackendsAuth_ReportsAuthReject(t *testing.T) {
    srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        if r.URL.Path == "/v1/models" {
            if r.Header.Get("Authorization") != "Bearer test-key" {
                w.WriteHeader(http.StatusUnauthorized)
                return
            }
            w.WriteHeader(http.StatusOK)
            _, _ = w.Write([]byte(`{"data":[]}`))
            return
        }
        w.WriteHeader(http.StatusOK)
    }))
    defer srv.Close()

    fails := ProbeBackendsAuth(context.Background(), map[string]config.BackendConfig{
        "good": {Type: "openai", BaseURL: srv.URL, APIKey: "test-key"},
        "bad": {Type: "openai", BaseURL: srv.URL, APIKey: "wrong-key"},
    }, 5*time.Second)
    if len(fails) != 1 {
        t.Fatalf("expected 1 auth failure, got %d: %v", len(fails), fails)
    }
    if fails[0].Backend != "bad" {
        t.Fatalf("expected failure on backend 'bad', got %q", fails[0].Backend)
    }
}

// #1008: backends without an api_key are skipped (nothing to mismatch), and a
// backend that does not implement /v1/models (404) is NOT an auth problem —
// no failure, no noise.
func TestProbeBackendsAuth_SkipsNoKeyAndMissingEndpoint(t *testing.T) {
    var modelsHits atomic.Int64
    srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        if r.URL.Path == "/v1/models" {
            modelsHits.Add(1)
            w.WriteHeader(http.StatusNotFound)
            return
        }
        w.WriteHeader(http.StatusOK)
    }))
    defer srv.Close()

    fails := ProbeBackendsAuth(context.Background(), map[string]config.BackendConfig{
        "nokey": {Type: "openai", BaseURL: srv.URL},
        "noendpoint": {Type: "openai", BaseURL: srv.URL, APIKey: "k"},
    }, 5*time.Second)
    if len(fails) != 0 {
        t.Fatalf("expected no auth failures, got %v", fails)
    }
    if modelsHits.Load() != 1 {
        t.Fatalf("expected only the keyed backend probed, hits=%d", modelsHits.Load())
    }
}

// #1008: an unreachable upstream (engine still warming) is NOT an auth
// failure — startup must not scream ERROR for a transport error.
func TestProbeBackendsAuth_UnreachableIsNotAuthFailure(t *testing.T) {
    fails := ProbeBackendsAuth(context.Background(), map[string]config.BackendConfig{
        "down": {Type: "fusion-mlx", BaseURL: "http://127.0.0.1:1", APIKey: "k"},
    }, 2*time.Second)
    if len(fails) != 0 {
        t.Fatalf("transport errors must not be reported as auth failures, got %v", fails)
    }
}
