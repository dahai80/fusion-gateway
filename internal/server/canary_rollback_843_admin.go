package server

import (
    "encoding/json"
    "log/slog"
    "net/http"

    "github.com/fusion-gateway/fusion-gateway/internal/middleware"
)

type canaryRollbackOverrideRequest struct {
    Model string `json:"model"`
    Role string `json:"role"`
    Reason string `json:"reason"`
}

func (s *Server) handleCanaryRollbackState(w http.ResponseWriter, r *http.Request) {
    if r.Method != http.MethodGet {
        writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
        return
    }
    controller := s.router.CanaryRollback()
    if controller == nil {
        writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "canary rollback controller unavailable"})
        return
    }
    writeJSON(w, http.StatusOK, map[string]interface{}{"roles": controller.Status()})
}

func (s *Server) handleCanaryRollbackHistory(w http.ResponseWriter, r *http.Request) {
    if r.Method != http.MethodGet {
        writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
        return
    }
    controller := s.router.CanaryRollback()
    if controller == nil {
        writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "canary rollback controller unavailable"})
        return
    }
    writeJSON(w, http.StatusOK, map[string]interface{}{"history": controller.History()})
}

func (s *Server) handleCanaryRollbackOverride(w http.ResponseWriter, r *http.Request) {
    if r.Method != http.MethodPost {
        writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
        return
    }
    controller := s.router.CanaryRollback()
    if controller == nil {
        writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "canary rollback controller unavailable"})
        return
    }
    principal := middleware.PrincipalFromContext(r.Context())
    actor := ""
    if principal != nil {
        actor = principal.Subject()
    }
    if actor == "" || actor == "anonymous" {
        writeJSON(w, http.StatusForbidden, map[string]string{"error": "verified admin identity required for audited override"})
        return
    }
    var req canaryRollbackOverrideRequest
    if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
        writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json body"})
        return
    }
    if err := controller.OverrideStable(req.Model, req.Role, actor, req.Reason); err != nil {
        slog.Warn("canary rollback override rejected", "model", req.Model, "role", req.Role, "actor", actor, "error", err)
        writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
        return
    }
    writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true})
}
