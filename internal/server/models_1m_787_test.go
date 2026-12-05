package server

import (
    "encoding/json"
    "net/http"
    "net/http/httptest"
    "testing"

    "github.com/fusion-gateway/fusion-gateway/internal/adapter"
    "github.com/fusion-gateway/fusion-gateway/internal/config"
)

// gateway#787: Anthropic clients (anthropic-version header) must see a
// "[1m]" variant per listed model so Claude Code's 1M-context beta path
// recognizes its own "glm-5[1m]" spelling; other clients keep the clean
// list.
func TestHandleModels1MVariantsForAnthropicClients(t *testing.T) {
    s := newTestServer()
    s.pool.Register("local-mlx", &mockProvider{
        name:   "local-mlx",
        models: []adapter.ModelInfo{{ID: "glm-5", OwnedBy: "fusion-mlx"}},
    }, config.BackendConfig{Type: "fusion-mlx", Enabled: true})

    fetch := func(header bool) []string {
        req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
        if header {
            req.Header.Set("anthropic-version", "2023-06-01")
        }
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
        ids := make([]string, 0, len(resp.Data))
        for _, m := range resp.Data {
            ids = append(ids, m.ID)
        }
        return ids
    }

    with := fetch(true)
    var found bool
    for _, id := range with {
        if id == "glm-5[1m]" {
            found = true
        }
    }
    if !found {
        t.Fatalf("anthropic client listing missing glm-5[1m] variant, got %v", with)
    }

    for _, id := range fetch(false) {
        if id == "glm-5[1m]" {
            t.Fatalf("non-anthropic listing must not carry [1m] variants")
        }
    }
}
