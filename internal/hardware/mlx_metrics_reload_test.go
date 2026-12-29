package hardware

import (
    "net/http"
    "net/http/httptest"
    "sync"
    "testing"
)

// #1008: hardware.mlx_metrics.url/api_key are consumed by the background
// collect loop while config reload may rewrite them. UpdateMLXMetricsConfig
// must make the new key visible to the next collect (this failed live: a
// rotated engine key kept 401-ing /metrics every 60s until a gateway
// restart, because the key was wired only at NewCollector time).
func TestUpdateMLXMetricsConfig_NewKeyReachesNextCollect(t *testing.T) {
    var mu sync.Mutex
    var gotAuth []string
    srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        mu.Lock()
        gotAuth = append(gotAuth, r.Header.Get("Authorization"))
        mu.Unlock()
        _, _ = w.Write([]byte("fusion_mlx_models_loaded 1\n"))
    }))
    defer srv.Close()

    oldURL, oldKey := mlxMetricsURL, mlxMetricsAPIKey
    defer func() { mlxMetricsURL, mlxMetricsAPIKey = oldURL, oldKey }()

    UpdateMLXMetricsConfig(srv.URL, "rotated-key")

    m := &HardwareMetrics{}
    if err := collectMLXMetrics(m); err != nil {
        t.Fatalf("collect failed: %v", err)
    }
    mu.Lock()
    defer mu.Unlock()
    if len(gotAuth) != 1 || gotAuth[0] != "Bearer rotated-key" {
        t.Fatalf("expected new key on next collect, got %v", gotAuth)
    }
    if m.MLXModelsLoaded != 1 {
        t.Fatalf("expected metrics parsed, got %d", m.MLXModelsLoaded)
    }
}

// #1008: a reload that clears the key must clear the header too (older
// engine without auth would reject a stale Bearer token).
func TestUpdateMLXMetricsConfig_ClearsKeyOnEmpty(t *testing.T) {
    var mu sync.Mutex
    var gotAuth []string
    srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        mu.Lock()
        gotAuth = append(gotAuth, r.Header.Get("Authorization"))
        mu.Unlock()
        _, _ = w.Write([]byte(""))
    }))
    defer srv.Close()

    oldURL, oldKey := mlxMetricsURL, mlxMetricsAPIKey
    defer func() { mlxMetricsURL, mlxMetricsAPIKey = oldURL, oldKey }()

    UpdateMLXMetricsConfig(srv.URL, "some-key")
    UpdateMLXMetricsConfig(srv.URL, "")

    if err := collectMLXMetrics(&HardwareMetrics{}); err != nil {
        t.Fatalf("collect failed: %v", err)
    }
    mu.Lock()
    defer mu.Unlock()
    if len(gotAuth) != 1 || gotAuth[0] != "" {
        t.Fatalf("expected no Authorization header after key cleared, got %v", gotAuth)
    }
}
