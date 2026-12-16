package config

import (
    "fmt"
    "log/slog"
    "sort"
    "strings"

    "gopkg.in/yaml.v3"
)

type RoleConstraints struct {
    RequiresJSONSchema bool `mapstructure:"requires_json_schema" yaml:"requires_json_schema"`
    SupportsImageInput bool `mapstructure:"supports_image_input" yaml:"supports_image_input"`
    MaxTokens int `mapstructure:"max_tokens" yaml:"max_tokens"`
    ContextWindow int `mapstructure:"context_window" yaml:"context_window"`
    WebGrounding bool `mapstructure:"web_grounding" yaml:"web_grounding"`
}

type RoleConfig struct {
    Primary string `mapstructure:"primary" yaml:"primary"`
    Fallback string `mapstructure:"fallback" yaml:"fallback"`
    Constraints RoleConstraints `mapstructure:"constraints" yaml:"constraints"`
    Overrides map[string]string `mapstructure:"overrides" yaml:"overrides"`
}

type ModelCapabilityConfig struct {
    SupportsJSONSchema bool `mapstructure:"supports_json_schema" yaml:"supports_json_schema" json:"supports_json_schema"`
    SupportsJSONObject bool `mapstructure:"supports_json_object" yaml:"supports_json_object" json:"supports_json_object"`
    SupportsGrammar bool `mapstructure:"supports_grammar" yaml:"supports_grammar" json:"supports_grammar"`
    StructuredOutputBackend string `mapstructure:"structured_output_backend" yaml:"structured_output_backend" json:"structured_output_backend"`
    RepairModel string `mapstructure:"repair_model" yaml:"repair_model" json:"repair_model,omitempty"`
    SupportsImageInput bool `mapstructure:"supports_image_input" yaml:"supports_image_input" json:"supports_image_input"`
    ContextWindow int `mapstructure:"context_window" yaml:"context_window" json:"context_window"`
    WebGrounding bool `mapstructure:"web_grounding" yaml:"web_grounding" json:"web_grounding"`
    MaxTokens int `mapstructure:"max_tokens" yaml:"max_tokens" json:"max_tokens"`
}

func loadRolesNamespace(cfg *Config, data []byte) {
    var raw struct {
        Roles map[string]RoleConfig `yaml:"roles"`
        ModelCapabilities map[string]ModelCapabilityConfig `yaml:"model_capabilities"`
    }
    if err := yaml.Unmarshal(data, &raw); err != nil {
        slog.Warn("roles and model capabilities raw parse failed", "error", err)
        cfg.Roles = nil
        cfg.ModelCapabilities = nil
        return
    }
    cfg.Roles = raw.Roles
    cfg.ModelCapabilities = raw.ModelCapabilities
    slog.Info("roles and model capabilities loaded", "roles", len(cfg.Roles), "capabilities", len(cfg.ModelCapabilities))
}

func validateRoles(cfg *Config) error {
    for role, definition := range cfg.Roles {
        if !strings.HasPrefix(role, "role:") || len(role) <= len("role:") {
            return fmt.Errorf("roles key %q must start with role:", role)
        }
        if strings.TrimSpace(definition.Primary) == "" {
            return fmt.Errorf("roles.%s.primary is required", role)
        }
        for _, candidate := range []string{definition.Primary, definition.Fallback} {
            if candidate == "" {
                continue
            }
            if err := validateRoleCandidate(cfg, role, candidate); err != nil {
                return err
            }
        }
        for tenant, candidate := range definition.Overrides {
            if strings.TrimSpace(tenant) == "" || strings.TrimSpace(candidate) == "" {
                return fmt.Errorf("roles.%s.overrides contains an empty tenant or candidate", role)
            }
            if err := validateRoleCandidate(cfg, role, candidate); err != nil {
                return err
            }
        }
    }
    for model, capability := range cfg.ModelCapabilities {
        backend := capability.StructuredOutputBackend
        switch backend {
        case "", "prompt_only", "xgrammar", "outlines", "openai", "gbnf":
        default:
            return fmt.Errorf("model_capabilities.%s.structured_output_backend %q is unsupported", model, backend)
        }
        if capability.ContextWindow < 0 || capability.MaxTokens < 0 {
            return fmt.Errorf("model_capabilities.%s numeric constraints must be >= 0", model)
        }
        if capability.RepairModel != "" {
            if err := validateRepairModel(cfg, model, capability.RepairModel); err != nil {
                return err
            }
        }
    }
    return nil
}

func localMLXBackend(cfg *Config) (string, bool) {
    names := make([]string, 0, len(cfg.Backends))
    for name, backend := range cfg.Backends {
        if backend.Type == "fusion-mlx" {
            names = append(names, name)
        }
    }
    if len(names) == 0 {
        return "", false
    }
    sort.Strings(names)
    return names[0], true
}

func ResolveRoleCandidate(cfg *Config, candidate string) ResolvedModel {
    if strings.HasPrefix(candidate, "mlx-community/") {
        if backend, ok := localMLXBackend(cfg); ok {
            return ResolvedModel{Requested: candidate, Bare: candidate, Backend: backend}
        }
    }
    return ResolveModel(candidate, cfg.Backends, cfg.Models)
}

func validateRepairModel(cfg *Config, model, repairModel string) error {
    resolved := ResolveRoleCandidate(cfg, repairModel)
    if _, ok := cfg.Backends[resolved.Backend]; !ok {
        return fmt.Errorf("model_capabilities.%s.repair_model %q references unknown backend %q", model, repairModel, resolved.Backend)
    }
    if resolved.Backend == "" {
        return fmt.Errorf("model_capabilities.%s.repair_model %q must use qualified backend/model form", model, repairModel)
    }
    if repairModel == model {
        return fmt.Errorf("model_capabilities.%s.repair_model must reference a different model", model)
    }
    if visited := map[string]bool{model: true}; !validRepairChain(cfg, resolved.Qualified(), visited) {
        return fmt.Errorf("model_capabilities.%s.repair_model creates a repair cycle", model)
    }
    return nil
}

func validRepairChain(cfg *Config, model string, visited map[string]bool) bool {
    if visited[model] {
        return false
    }
    visited[model] = true
    next := cfg.ModelCapabilities[model].RepairModel
    if next == "" {
        return true
    }
    return validRepairChain(cfg, ResolveRoleCandidate(cfg, next).Qualified(), visited)
}

func validateRoleCandidate(cfg *Config, role, candidate string) error {
    resolved := ResolveRoleCandidate(cfg, candidate)
    if _, ok := cfg.Backends[resolved.Backend]; !ok {
        return fmt.Errorf("roles.%s candidate %q references unknown backend %q", role, candidate, resolved.Backend)
    }
    if resolved.Backend == "" || strings.TrimSpace(resolved.Bare) == "" {
        return fmt.Errorf("roles.%s candidate %q must use qualified backend/model form", role, candidate)
    }
    capability := cfg.ModelCapabilities[resolved.Qualified()]
    constraints := cfg.Roles[role].Constraints
    if constraints.RequiresJSONSchema && !capability.SupportsJSONSchema {
        return fmt.Errorf("roles.%s candidate %q violates requires_json_schema", role, candidate)
    }
    if constraints.SupportsImageInput && !capability.SupportsImageInput {
        return fmt.Errorf("roles.%s candidate %q violates supports_image_input", role, candidate)
    }
    if constraints.ContextWindow > 0 && capability.ContextWindow < constraints.ContextWindow {
        return fmt.Errorf("roles.%s candidate %q violates context_window", role, candidate)
    }
    if constraints.MaxTokens > 0 && capability.MaxTokens < constraints.MaxTokens {
        return fmt.Errorf("roles.%s candidate %q violates max_tokens", role, candidate)
    }
    if constraints.WebGrounding && !capability.WebGrounding {
        return fmt.Errorf("roles.%s candidate %q violates web_grounding", role, candidate)
    }
    return nil
}
