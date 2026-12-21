package server

import (
    "encoding/json"
    "net/http"
    "net/http/httptest"
    "testing"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/adapter"
    "github.com/fusion-gateway/fusion-gateway/internal/config"
)

// #914: an unreachable cloud provider must not consume the caller's whole
// health-check budget. fusion-code times /v1/models out at 3s; the legacy
// per-provider timeout (3s) let one dead cloud backend stall every local
// health probe to exactly that deadline. Cloud discovery now gets a shorter
// budget so local models are served well under it.
func Test914_ModelsNotBlockedByDeadCloudProvider(t *testing.T) {
    s := newTestServer()
    s.pool.Register("local-mlx", &mockProvider{
        name:   "local-mlx",
        models: []adapter.ModelInfo{{ID: "qwen3", OwnedBy: "fusion-mlx"}},
    }, config.BackendConfig{Type: "fusion-mlx", Enabled: true})
    s.pool.Register("cloud-dead", &blockingProvider{
        mockProvider: mockProvider{name: "cloud-dead"},
    }, config.BackendConfig{Type: "openai-compatible", Enabled: true})

    req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
    rec := httptest.NewRecorder()

    start := time.Now()
    s.handleModels(rec, req)
    elapsed := time.Since(start)

    if elapsed >= 2*time.Second {
        t.Fatalf("dead cloud provider stalled /v1/models for %v (must return well under the 3s caller budget)", elapsed)
    }
    if rec.Code != http.StatusOK {
        t.Fatalf("expected 200, got %d", rec.Code)
    }
    var resp struct {
        Data []adapter.ModelInfo `json:"data"`
    }
    if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
        t.Fatalf("decode response: %v", err)
    }
    foundLocal := false
    for _, m := range resp.Data {
        if m.ID == "qwen3" {
            foundLocal = true
        }
    }
    if !foundLocal {
        t.Fatalf("local model qwen3 must still be served, got %+v", resp.Data)
    }
}

// Local providers keep the full 3s budget: a slow-but-alive local engine must
// not have its catalog truncated by the shorter cloud discovery window.
func Test914_LocalProviderKeepsFullTimeout(t *testing.T) {
    s := newTestServer()
    s.pool.Register("local-mlx", &blockingProvider{
        mockProvider: mockProvider{name: "local-mlx"},
    }, config.BackendConfig{Type: "fusion-mlx", Enabled: true})

    req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
    rec := httptest.NewRecorder()

    start := time.Now()
    s.handleModels(rec, req)
    elapsed := time.Since(start)

    if elapsed < 2*time.Second {
        t.Fatalf("local provider returned after %v; it must keep the full 3s per-provider budget", elapsed)
    }
    if elapsed >= 4*time.Second {
        t.Fatalf("local provider blocked for %v; expected ~3s per-provider timeout", elapsed)
    }
}
