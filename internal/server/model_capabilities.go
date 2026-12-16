package server

import (
    "encoding/json"
    "log/slog"
    "net/http"
    "strings"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/middleware"
)

func (s *Server) handleModelCapabilities(w http.ResponseWriter, r *http.Request, modelID string) {
    if r.Method != http.MethodGet {
        w.Header().Set("Allow", http.MethodGet)
        writeTypedGatewayError(w, http.StatusMethodNotAllowed, "method_not_allowed", "capabilities metadata is read-only")
        return
    }
    resolved := s.resolveModelIdentity(modelID)
    if !middleware.CheckModelAllowlist(r, resolved.Bare) || (resolved.Backend != "" && !middleware.CheckBackendAccess(r, resolved.Backend)) {
        slog.Warn("model capabilities rejected by access policy", "model", modelID)
        writeTypedGatewayError(w, http.StatusForbidden, "model_not_allowed", "model is not allowed for this API key")
        return
    }
    snap := s.snapshot()
    capability := capabilityForModel(snap.Config, resolved)
    w.Header().Set("Content-Type", "application/json")
    if err := json.NewEncoder(w).Encode(capability); err != nil {
        slog.Error("encode model capabilities failed", "model", modelID, "error", err)
    }
}

func capabilityForModel(cfg config.Config, model config.ResolvedModel) config.ModelCapabilityConfig {
    capability, ok := cfg.ModelCapabilities[model.Qualified()]
    if !ok {
        capability, ok = cfg.ModelCapabilities[model.Bare]
    }
    if !ok {
        return config.ModelCapabilityConfig{}
    }
    if !capability.SupportsJSONSchema && (capability.StructuredOutputBackend == "xgrammar" || capability.StructuredOutputBackend == "outlines") {
        capability.StructuredOutputBackend = "prompt_only"
        capability.SupportsGrammar = false
    }
    return capability
}

func isJSONSchemaRequest(format any) bool {
    root, ok := format.(map[string]any)
    if !ok {
        return false
    }
    requestType, ok := root["type"].(string)
    return ok && strings.EqualFold(requestType, "json_schema")
}
