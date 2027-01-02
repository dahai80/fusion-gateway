package config

import "testing"

// #1038: the R7/C1 placeholder guard runs after normalizeBackends resolved
// api_key_env, so an env-resolved credential that happens to carry a stub
// marker prefix ("fg-", the ecosystem default mlx key family) fails config
// load even though the operator supplied it deliberately via the
// documented env seam. Env-resolved keys are operator-provided at runtime,
// not shipped template stubs: the guard must apply to config-literal keys
// only.
func Test1038_EnvResolvedBackendKeySkipsPlaceholderGuard(t *testing.T) {
    t.Setenv("FUSION_CLIENT_KEY", "")
    t.Setenv("FUSION_MLX_API_KEY", "")
    t.Setenv("TEST_MLX_CRED_1038", "fg-98e25f939a239e2a10845451cf9c7b10")
    cfg := DefaultConfig()
    cfg.Backends = map[string]BackendConfig{
        "fusion-mlx": {
            Type:      "fusion-mlx",
            BaseURL:   "http://127.0.0.1:11434",
            APIKeyEnv: "TEST_MLX_CRED_1038",
            Enabled:   true,
        },
    }
    normalizeBackends(&cfg)
    if err := validate(&cfg); err != nil {
        t.Fatalf("#1038: env-resolved backend key must not trip the placeholder guard, got: %v", err)
    }

    // The same value as a config-literal api_key stays strictly checked.
    // Fresh config: a struct copy would carry the apiKeyFromEnv marker set
    // by normalizeBackends above, which is exactly what must NOT apply to a
    // literal key.
    literal := DefaultConfig()
    literal.Backends = map[string]BackendConfig{
        "fusion-mlx": {
            Type:    "fusion-mlx",
            BaseURL: "http://127.0.0.1:11434",
            APIKey:  "fg-98e25f939a239e2a10845451cf9c7b10",
            Enabled: true,
        },
    }
    if err := validate(&literal); err == nil {
        t.Fatal("#1038: literal config api_key with the fg- prefix must still be rejected")
    }
}
