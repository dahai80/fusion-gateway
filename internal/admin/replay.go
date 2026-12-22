package admin

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/fusion-gateway/fusion-gateway/internal/config"
	"github.com/fusion-gateway/fusion-gateway/internal/httpx"
)

// replayTimeout bounds the whole replay round-trip. Non-stream is forced, so
// a local engine computes the ENTIRE generation before the first response
// byte — the loopback transport's local header-wait default (300s, #208)
// matches this.
const replayTimeout = 300 * time.Second

// replayMaxBody caps the re-sent request body. Captured bodies are already
// capped by persistence capture.max_body_bytes; this is a second guard.
const replayMaxBody = 4 << 20

// replayResponse is the /admin/api/insights/logs/{id}/replay payload.
type replayResponse struct {
	ID       string          `json:"id"`
	Endpoint string          `json:"endpoint"`
	Status   int             `json:"status"`
	Response json.RawMessage `json:"response"`
}

// handleInsightsLogReplay — POST /admin/api/insights/logs/{id}/replay
// (plan §8): server-side replay. Re-sends the STORED request body to this
// gateway's own /v1 endpoint with stream forced off (a replay must return a
// complete answer, not a live SSE the admin API would have to re-pump), via
// loopback HTTP so the full production chain (auth → routing → adapter →
// logging) executes — the replay itself shows up in the Explorer as a new
// row, which is the desired evidence trail.
func (h *Handler) handleInsightsLogReplay(w http.ResponseWriter, r *http.Request, id string) {
	if h.insights == nil {
		h.insightsUnavailable(w)
		return
	}
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	evidence, body, err := h.insights.ReplayEvidence(r.Context(), id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			slog.Warn("replay skipped: no captured evidence", "id", id)
			writeError(w, http.StatusConflict, "no captured request body to replay")
			return
		}
		slog.Warn("replay evidence fetch failed", "id", id, "error", err)
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	if len(body) > replayMaxBody {
		writeError(w, http.StatusRequestEntityTooLarge, "captured body exceeds replay cap")
		return
	}
	body, endpoint, err := replayNormalize(body, evidence.Endpoint)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	snap := config.GetSnapshot()
	masterKey := snap.Config.Auth.MasterKey
	if masterKey == "" {
		writeError(w, http.StatusServiceUnavailable, "no master key configured for replay auth")
		return
	}
	host := snap.Config.Server.Host
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	target := "http://" + host + ":" + strconv.Itoa(snap.Config.Server.Port) + endpoint

	client := &http.Client{
		Timeout:   replayTimeout,
		Transport: httpx.TransportForBackend(config.BackendConfig{BaseURL: "http://" + host}),
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+masterKey)
	resp, err := client.Do(req)
	if err != nil {
		slog.Warn("replay loopback request failed", "id", id, "target", target, "error", err)
		writeError(w, http.StatusBadGateway, "replay request failed: "+err.Error())
		return
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, replayMaxBody))
	if err != nil {
		slog.Warn("replay response read failed", "id", id, "error", err)
		writeError(w, http.StatusBadGateway, "replay response read failed: "+err.Error())
		return
	}
	actor := "admin"
	if claims := GetAdminClaims(r.Context()); claims != nil && claims.Username != "" {
		actor = claims.Username
	}
	h.auditEvent("info", "log_replayed", map[string]any{
		"id": id, "endpoint": endpoint, "status": resp.StatusCode, "by": actor,
	})
	slog.Info("log replayed", "id", id, "endpoint", endpoint, "status", resp.StatusCode, "by", actor)
	writeJSON(w, http.StatusOK, replayResponse{
		ID:       id,
		Endpoint: endpoint,
		Status:   resp.StatusCode,
		Response: json.RawMessage(respBody),
	})
}

// replayNormalize forces stream=false and strips credential-shaped fields.
// The persisted request endpoint is the only replay route; body shape never
// selects an endpoint.
func replayNormalize(body []byte, endpoint string) ([]byte, string, error) {
	if !isGenerationEndpoint(endpoint) || strings.ContainsAny(endpoint, "?#") {
		return nil, "", fmt.Errorf("stored request endpoint is not replayable: %q", endpoint)
	}
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		return nil, "", err
	}
	delete(m, "stream")
	m["stream"] = false
	for _, k := range []string{"api_key", "apiKey", "authorization", "Authorization", "password"} {
		delete(m, k)
	}
	out, err := json.Marshal(m)
	if err != nil {
		return nil, "", err
	}
	return out, endpoint, nil
}
