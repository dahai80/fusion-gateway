package config

import (
    "os"
    "path/filepath"
    "strings"
    "testing"
)

func TestValidateRolesRequiresQualifiedCandidatesAndJSONCapability(t *testing.T) {
    cfg := DefaultConfig()
    cfg.Server.Port = 11432
    cfg.Backends = map[string]BackendConfig{
        "local": {Enabled: true},
        "cloud": {Enabled: true},
    }
    cfg.Roles = map[string]RoleConfig{
        "role:editor_json": {
            Primary: "local/editor",
            Fallback: "cloud/editor",
            Constraints: RoleConstraints{RequiresJSONSchema: true},
        },
    }
    if err := validate(&cfg); err == nil || !strings.Contains(err.Error(), "requires_json_schema") {
        t.Fatalf("expected missing json_schema capability to fail validation, got %v", err)
    }

    cfg.ModelCapabilities = map[string]ModelCapabilityConfig{
        "local/editor": {SupportsJSONSchema: true, StructuredOutputBackend: "xgrammar"},
        "cloud/editor": {SupportsJSONSchema: true, StructuredOutputBackend: "openai"},
    }
    if err := validate(&cfg); err != nil {
        t.Fatalf("valid role config rejected: %v", err)
    }
}

func TestLoadAndReloadRolesPreserveDottedCapabilityModels(t *testing.T) {
    path := filepath.Join(t.TempDir(), "config.yaml")
    base := `server:
  port: 11432
admin:
  jwt_secret: test-secret-that-is-long-enough-for-validation
backends:
  cloud:
    type: openai-compatible
    base_url: https://example.invalid/v1
    enabled: true
roles:
  role:patch:
    primary: cloud/patch.v1
model_capabilities:
  cloud/patch.v1:
    supports_json_schema: true
    structured_output_backend: openai
`
    if err := os.WriteFile(path, []byte(base), 0o600); err != nil {
        t.Fatal(err)
    }
    snap, err := Load(path)
    if err != nil {
        t.Fatalf("load roles: %v", err)
    }
    if snap.Config.Roles["role:patch"].Primary != "cloud/patch.v1" || !snap.Config.ModelCapabilities["cloud/patch.v1"].SupportsJSONSchema {
        t.Fatalf("dotted model keys corrupted on load: roles=%#v capabilities=%#v", snap.Config.Roles, snap.Config.ModelCapabilities)
    }
    updated := strings.Replace(base, "cloud/patch.v1", "cloud/patch.v2", -1)
    if err := os.WriteFile(path, []byte(updated), 0o600); err != nil {
        t.Fatal(err)
    }
    snap, err = Reload(path)
    if err != nil {
        t.Fatalf("reload roles: %v", err)
    }
    if snap.Config.Roles["role:patch"].Primary != "cloud/patch.v2" || !snap.Config.ModelCapabilities["cloud/patch.v2"].SupportsJSONSchema {
        t.Fatalf("dotted model keys corrupted on reload: roles=%#v capabilities=%#v", snap.Config.Roles, snap.Config.ModelCapabilities)
    }
}

func TestValidateRolesRejectsCapabilityConstraintViolations(t *testing.T) {
    tests := []struct {
        name string
        constraint RoleConstraints
        capability ModelCapabilityConfig
        want string
    }{
        {"image", RoleConstraints{SupportsImageInput: true}, ModelCapabilityConfig{}, "supports_image_input"},
        {"context", RoleConstraints{ContextWindow: 8192}, ModelCapabilityConfig{ContextWindow: 4096}, "context_window"},
        {"output", RoleConstraints{MaxTokens: 2048}, ModelCapabilityConfig{MaxTokens: 1024}, "max_tokens"},
        {"web", RoleConstraints{WebGrounding: true}, ModelCapabilityConfig{}, "web_grounding"},
    }
    for _, tc := range tests {
        t.Run(tc.name, func(t *testing.T) {
            cfg := DefaultConfig()
            cfg.Server.Port = 11432
            cfg.Backends = map[string]BackendConfig{"cloud": {Enabled: true}}
            cfg.Roles = map[string]RoleConfig{"role:strict": {Primary: "cloud/model", Constraints: tc.constraint}}
            cfg.ModelCapabilities = map[string]ModelCapabilityConfig{"cloud/model": tc.capability}
            if err := validate(&cfg); err == nil || !strings.Contains(err.Error(), tc.want) {
                t.Fatalf("constraint violation not rejected: %v", err)
            }
        })
    }
}

func TestValidateModelCapabilitiesRejectsUnknownRepairBackend(t *testing.T) {
    cfg := DefaultConfig()
    cfg.Server.Port = 11432
    cfg.Backends = map[string]BackendConfig{"cloud": {Enabled: true}}
    cfg.ModelCapabilities = map[string]ModelCapabilityConfig{"cloud/model": {RepairModel: "missing/helper"}}
    if err := validate(&cfg); err == nil || !strings.Contains(err.Error(), "unknown backend") {
        t.Fatalf("unknown repair backend not rejected: %v", err)
    }
}

func TestValidateRolesAcceptsIssueMLXCommunityCandidate(t *testing.T) {
    cfg := DefaultConfig()
    cfg.Server.Port = 11432
    cfg.Backends = map[string]BackendConfig{
        "fusion-mlx": {Type: "fusion-mlx", Enabled: true},
        "dashscope": {Type: "dashscope", Enabled: true},
    }
    cfg.Roles = map[string]RoleConfig{
        "role:editor_json": {
            Primary: "mlx-community/Qwen3-32B-4bit",
            Fallback: "dashscope/qwen3-32b-instruct",
            Constraints: RoleConstraints{RequiresJSONSchema: true, MaxTokens: 4096},
        },
    }
    cfg.ModelCapabilities = map[string]ModelCapabilityConfig{
        "fusion-mlx/mlx-community/Qwen3-32B-4bit": {SupportsJSONSchema: true, StructuredOutputBackend: "xgrammar", MaxTokens: 4096},
        "dashscope/qwen3-32b-instruct": {SupportsJSONSchema: true, StructuredOutputBackend: "openai", MaxTokens: 4096},
    }
    if err := validate(&cfg); err != nil {
        t.Fatalf("issue-compatible role candidates rejected: %v", err)
    }
}

func TestStructuredRepairResolverUsesIssueLocalModel(t *testing.T) {
    cfg := DefaultConfig()
    cfg.Server.Port = 11432
    cfg.Backends = map[string]BackendConfig{"fusion-mlx": {Type: "fusion-mlx", Enabled: true}}
    cfg.ModelCapabilities = map[string]ModelCapabilityConfig{
        "fusion-mlx/local-source": {RepairModel: "mlx-community/Qwen3-32B-4bit"},
    }
    if err := validate(&cfg); err != nil {
        t.Fatalf("local helper rejected: %v", err)
    }
    resolved := ResolveRoleCandidate(&cfg, cfg.ModelCapabilities["fusion-mlx/local-source"].RepairModel)
    if resolved.Backend != "fusion-mlx" || resolved.Bare != "mlx-community/Qwen3-32B-4bit" {
        t.Fatalf("local helper resolution = %+v", resolved)
    }
}

func TestResolveRoleCandidateUsesLexicographicLocalBackend(t *testing.T) {
    cfg := DefaultConfig()
    cfg.Backends = map[string]BackendConfig{
        "fusion-mlx-z": {Type: "fusion-mlx", Enabled: true},
        "fusion-mlx-a": {Type: "fusion-mlx", Enabled: true},
    }
    for attempt := 0; attempt < 100; attempt++ {
        resolved := ResolveRoleCandidate(&cfg, "mlx-community/Qwen3-32B-4bit")
        if resolved.Backend != "fusion-mlx-a" {
            t.Fatalf("local backend selection not deterministic: %q", resolved.Backend)
        }
    }
}

func TestValidateRolesRejectsUnknownRoleCandidateBackend(t *testing.T) {
    cfg := DefaultConfig()
    cfg.Server.Port = 11432
    cfg.Roles = map[string]RoleConfig{
        "role:chat_default": {Primary: "missing/model"},
    }
    if err := validate(&cfg); err == nil || !strings.Contains(err.Error(), "unknown backend") {
        t.Fatalf("expected unknown candidate backend to fail validation, got %v", err)
    }
}
