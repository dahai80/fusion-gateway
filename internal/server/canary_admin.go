package server

import (
    "encoding/json"
    "log/slog"
    "net/http"
    "strings"

    "github.com/fusion-gateway/fusion-gateway/internal/observability"
    "github.com/fusion-gateway/fusion-gateway/internal/router"
)

// canaryAdminHandlers (#836, dahai80/fusion-trainer#181): nightly-flywheel
// canary surfaces. The trainer registers the freshly gated LoRA adapter at
// a low traffic share after each nightly round (best-effort fail-soft on
// its side), promotes on the next day's gated eval, and DELETEs on
// rollback. Auth = the /v1/* fg-key chain (withMiddleware), same plane the
// trainer already holds for the fine-tune proxy.
//
// API namespace follows #836 (/admin/api/canary/*); #834's
// /admin/api/routing/{canary,promote} proposal is superseded by these
// routes (noted on that issue).

type canaryRegisterRequest struct {
    Model        string  `json:"model"`
    Adapter      string  `json:"adapter"`
    TrafficShare float64 `json:"traffic_share"`
    Sticky       bool    `json:"sticky"`
}

type canaryPromoteRequest struct {
    Model   string `json:"model"`
    Adapter string `json:"adapter"`
}

// handleCanaryRegister: POST /admin/api/canary/register
func (s *Server) handleCanaryRegister(w http.ResponseWriter, r *http.Request) {
    if r.Method != http.MethodPost {
        writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
        return
    }
    reg := s.router.Canary()
    if reg == nil {
        writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "canary registry unavailable"})
        return
    }
    var req canaryRegisterRequest
    if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
        writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json body"})
        return
    }
    if err := reg.Register(req.Model, req.Adapter, req.TrafficShare, req.Sticky); err != nil {
        slog.Warn("canary register rejected", "model", req.Model, "adapter", req.Adapter, "error", err)
        writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
        return
    }
    slog.Info("canary registered via admin api",
        "model", req.Model, "adapter", req.Adapter,
        "traffic_share", req.TrafficShare, "sticky", req.Sticky)
    writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true})
}

// handleCanaryDelete: DELETE /admin/api/canary/{adapter} — rollback path.
func (s *Server) handleCanaryDelete(w http.ResponseWriter, r *http.Request) {
    if r.Method != http.MethodDelete {
        writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
        return
    }
    adapter := strings.TrimPrefix(r.URL.Path, "/admin/api/canary/")
    if adapter == "" || strings.Contains(adapter, "/") {
        writeJSON(w, http.StatusBadRequest, map[string]string{"error": "adapter id required in path"})
        return
    }
    reg := s.router.Canary()
    if reg == nil {
        writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "canary registry unavailable"})
        return
    }
    if !reg.Delete(adapter) {
        writeJSON(w, http.StatusNotFound, map[string]string{"error": "canary adapter not registered"})
        return
    }
    writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true})
}

// handleCanaryList: GET /admin/api/canary — registry readback for ops.
func (s *Server) handleCanaryList(w http.ResponseWriter, r *http.Request) {
    if r.Method != http.MethodGet {
        writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
        return
    }
    reg := s.router.Canary()
    if reg == nil {
        writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "canary registry unavailable"})
        return
    }
    entries := reg.List()
    if entries == nil {
        entries = []router.CanaryEntry{}
    }
    writeJSON(w, http.StatusOK, map[string]interface{}{"canaries": entries})
}

// handleCanaryPromote: POST /admin/api/canary/promote — pins the canary at
// 100% traffic for its model (atomic share flip; no mixed-routing window).
func (s *Server) handleCanaryPromote(w http.ResponseWriter, r *http.Request) {
    if r.Method != http.MethodPost {
        writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
        return
    }
    reg := s.router.Canary()
    if reg == nil {
        writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "canary registry unavailable"})
        return
    }
    var req canaryPromoteRequest
    if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
        writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json body"})
        return
    }
    if !reg.Promote(req.Model, req.Adapter) {
        writeJSON(w, http.StatusNotFound, map[string]string{"error": "canary (model, adapter) pair not registered"})
        return
    }
    observability.CanaryRoutedTotal(req.Model, "promoted")
    writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true})
}
