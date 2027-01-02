package server

import (
    "context"
    "encoding/json"
    "errors"
    "fmt"
    "net/http"
    "net/http/httptest"
    "sync/atomic"
    "testing"

    "github.com/fusion-gateway/fusion-gateway/internal/adapter"
    "github.com/fusion-gateway/fusion-gateway/internal/config"
)

// flakyProvider simulates the #1037 marginal cloud relay: the first listing
// succeeds, every later one fails (timeout / connection error).
type flakyProvider struct {
    mockProvider
    calls int32
}

func (f *flakyProvider) ListModels(ctx context.Context) ([]adapter.ModelInfo, error) {
    if atomic.AddInt32(&f.calls, 1) >= 2 {
        return nil, errors.New("connection refused")
    }
    return f.models, nil
}

// #1037: a marginal cloud backend that intermittently fails its live
// listing must not churn the merged /v1/models catalog — clients diffing
// the list saw ids flap in and out every few seconds. After one successful
// listing, a failing provider serves its last known catalog (stale but
// stable) instead of being dropped.
func Test1037_FailingProviderServesLastKnownCatalog(t *testing.T) {
    s := newTestServer()
    flaky := &flakyProvider{
        mockProvider: mockProvider{
            name:   "cloud-flaky",
            models: []adapter.ModelInfo{{ID: "kimi/k3.2-flash", OwnedBy: "cloud"}},
        },
    }
    s.pool.Register("cloud-flaky", flaky, config.BackendConfig{Type: "openai-compatible", Enabled: true})

    fetch := func() []adapter.ModelInfo {
        req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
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
        return resp.Data
    }

    first := fetch()
    if len(first) != 1 || first[0].ID != "kimi/k3.2-flash" {
        t.Fatalf("first listing should contain the flaky id, got %+v", first)
    }

    second := fetch() // provider now fails
    found := false
    for _, m := range second {
        if m.ID == "kimi/k3.2-flash" {
            found = true
        }
    }
    if !found {
        t.Fatalf("#1037: failing listing dropped the provider's ids instead of serving the last known catalog, got %+v", second)
    }
}

// The guard must not resurrect a provider that NEVER listed successfully —
// a misconfigured backend stays invisible (existing #29 behavior).
func Test1037_NeverListedProviderStillSkipped(t *testing.T) {
    s := newTestServer()
    s.pool.Register("cloud-dead", &mockProvider{
        name:      "cloud-dead",
        modelsErr: fmt.Errorf("connection refused"),
    }, config.BackendConfig{Type: "openai-compatible", Enabled: true})

    req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
    rec := httptest.NewRecorder()
    s.handleModels(rec, req)
    var resp struct {
        Data []adapter.ModelInfo `json:"data"`
    }
    if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
        t.Fatalf("decode response: %v", err)
    }
    if len(resp.Data) != 0 {
        t.Fatalf("provider without a prior successful listing must stay skipped, got %+v", resp.Data)
    }
}
