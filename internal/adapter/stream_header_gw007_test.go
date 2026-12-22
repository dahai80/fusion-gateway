package adapter

import (
    "net/http"
    "testing"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
)

// GW-007: the stream clone helpers used to overwrite the factory-resolved
// ResponseHeaderTimeout with the overall backend timeout. That made an
// explicit response_header_timeout setting dead on the stream half and
// changed stall behavior for unset local/cloud values. The stream transport
// must carry exactly what httpx.resolveResponseHeaderTimeout resolves.
func streamHeaderTPTGW007(t *testing.T, c *http.Client) *http.Transport {
    t.Helper()
    if c == nil || c.Transport == nil {
        t.Fatal("nil client or transport")
    }
    tpt, ok := c.Transport.(*http.Transport)
    if !ok {
        t.Fatalf("Transport not *http.Transport: %T", c.Transport)
    }
    return tpt
}

func TestGW007StreamHeaderTimeoutRespectsExplicitConfig(t *testing.T) {
    // Cloud backend: explicit 30s header cap vs 300s overall timeout.
    // The old clone set RHT=300s (overall), silencing the explicit setting.
    cfg := config.BackendConfig{
        BaseURL:               "https://api.example.com/v1",
        APIKey:                "k",
        Timeout:               300 * time.Second,
        ResponseHeaderTimeout: 30 * time.Second,
    }
    want := 30 * time.Second
    checks := map[string]*http.Client{
        "openai_compatible": NewOpenAICompatibleProvider("oc", cfg).streamHTTPClient,
        "anthropic":         NewAnthropicProvider("anthropic", cfg).streamHTTPClient,
        "fusion_mlx_cloud":  NewFusionMLXProvider(cfg, config.RoutingConfig{}).streamHTTPClient,
        "volcengine":        NewVolcengineProvider("volc", cfg).streamHTTPClient,
    }
    for name, c := range checks {
        if got := streamHeaderTPTGW007(t, c).ResponseHeaderTimeout; got != want {
            t.Errorf("%s: stream ResponseHeaderTimeout: want %v (factory-resolved explicit), got %v", name, want, got)
        }
    }
}

func TestGW007StreamHeaderTimeoutUsesLocalDefault(t *testing.T) {
    // Local backend with no explicit values: factory resolves 300s (local
    // default, no Timeout cap). The old clone set 120s (overall default).
    cfg := config.BackendConfig{
        BaseURL: "http://127.0.0.1:11434/v1",
        APIKey:  "k",
        Type:    "fusion-mlx",
    }
    want := 300 * time.Second
    checks := map[string]*http.Client{
        "fusion_mlx":        NewFusionMLXProvider(cfg, config.RoutingConfig{}).streamHTTPClient,
        "openai_compatible": NewOpenAICompatibleProvider("oc", cfg).streamHTTPClient,
        "anthropic":         NewAnthropicProvider("anthropic", cfg).streamHTTPClient,
        "azure_openai":      NewAzureOpenAIProvider("azure", cfg).streamHTTPClient,
    }
    for name, c := range checks {
        if got := streamHeaderTPTGW007(t, c).ResponseHeaderTimeout; got != want {
            t.Errorf("%s: stream ResponseHeaderTimeout: want %v (factory-resolved local default), got %v", name, want, got)
        }
    }
}
