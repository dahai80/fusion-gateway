package server

// #940: when a local provider's live listing fails (engine restart rotated
// its API key, listing answers 401), the gateway catalog must not silently
// drop every engine-local id while chat routing still serves them. The last
// known local catalog is served as a fallback, and every entry carries a
// locality marker so offline-boundary consumers can filter without probing.

import (
    "encoding/json"
    "fmt"
    "net/http"
    "net/http/httptest"
    "testing"

    "github.com/fusion-gateway/fusion-gateway/internal/adapter"
    "github.com/fusion-gateway/fusion-gateway/internal/config"
)

// Local listing fails (engine 401 after key rotation) but the provider still
// holds the last known model set: the catalog must keep the engine-local ids.
func Test940_LocalListingFailServesCachedCatalog(t *testing.T) {
    s := newTestServer()
    s.pool.Register("fusion-mlx", &mockProvider{
        name:      "fusion-mlx",
        modelsErr: fmt.Errorf("list models returned status 401"),
        cachedModels: []adapter.ModelInfo{
            {ID: "qwen3.5-4b-4bit-mtp", OwnedBy: "local", Loaded: true},
            {ID: "qwen3.5-9b", OwnedBy: "local"},
        },
    }, config.BackendConfig{Type: "fusion-mlx", Enabled: true})

    req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
    req = req.WithContext(config.WithSnapshot(req.Context(), s.cfg))
    rec := httptest.NewRecorder()
    s.handleModels(rec, req)

    if rec.Code != http.StatusOK {
        t.Fatalf("expected 200, got %d", rec.Code)
    }
    var resp struct {
        Data []adapter.ModelInfo `json:"data"`
    }
    if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
        t.Fatalf("decode response: %v", err)
    }
    idsMap := map[string]adapter.ModelInfo{}
    for _, m := range resp.Data {
        idsMap[m.ID] = m
    }
    m, ok := idsMap["qwen3.5-4b-4bit-mtp"]
    if !ok {
        t.Fatalf("cached engine-local id missing from catalog after listing failure: %+v", ids(resp.Data))
    }
    if !m.Local {
        t.Errorf("engine-local entry must carry local=true, got %+v", m)
    }
    if !m.Loaded {
        t.Errorf("cached loaded flag must survive the fallback, got %+v", m)
    }
    if _, ok := idsMap["qwen3.5-9b"]; !ok {
        t.Errorf("second cached id missing: %+v", ids(resp.Data))
    }
}

// Locality marker: live local provider entries carry local=true, cloud
// entries leave it unset.
func Test940_LocalFlagOnLiveEntries(t *testing.T) {
    s := newTestServer()
    s.pool.Register("glm52", &mockProvider{
        name:   "glm52",
        models: []adapter.ModelInfo{{ID: "claude-x", OwnedBy: "anthropic"}},
    }, config.BackendConfig{Type: "anthropic", Enabled: true})
    s.pool.Register("fusion-mlx", &mockProvider{
        name:   "fusion-mlx",
        models: []adapter.ModelInfo{{ID: "qwen3", OwnedBy: "local"}},
    }, config.BackendConfig{Type: "fusion-mlx", Enabled: true})

    req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
    req = req.WithContext(config.WithSnapshot(req.Context(), s.cfg))
    rec := httptest.NewRecorder()
    s.handleModels(rec, req)

    var resp struct {
        Data []adapter.ModelInfo `json:"data"`
    }
    if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
        t.Fatalf("decode response: %v", err)
    }
    idsMap := map[string]adapter.ModelInfo{}
    for _, m := range resp.Data {
        idsMap[m.ID] = m
    }
    if m := idsMap["qwen3"]; !m.Local {
        t.Errorf("live local entry must carry local=true, got %+v", m)
    }
    if m := idsMap["claude-x"]; m.Local {
        t.Errorf("cloud entry must not carry local=true, got %+v", m)
    }
}
