package admin

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/fusion-gateway/fusion-gateway/internal/config"
	"github.com/fusion-gateway/fusion-gateway/internal/httpx"
	"github.com/fusion-gateway/fusion-gateway/internal/insights"
	"github.com/fusion-gateway/fusion-gateway/internal/middleware"
)

const replayTimeout = 300 * time.Second
const replayMaxBody = 4 << 20

type ReplayRequest struct {
	ConfirmLive     bool `json:"confirm_live"`
	ClientTimeoutMS int  `json:"client_timeout_ms,omitempty"`
}

type ReplayResponse struct {
	ReplayID           string          `json:"replay_id"`
	OriginalRequestID  string          `json:"original_request_id"`
	NewRequestID       string          `json:"new_request_id,omitempty"`
	Endpoint           string          `json:"endpoint"`
	Status             int             `json:"status"`
	Outcome            string          `json:"outcome"`
	StartedAt          time.Time       `json:"started_at"`
	FinishedAt         time.Time       `json:"finished_at"`
	Transformations    []string        `json:"transformations"`
	EffectiveTimeoutMS int             `json:"effective_timeout_ms"`
	Response           json.RawMessage `json:"response,omitempty"`
}

type ReplayExecutor interface {
	Do(req *http.Request) (*http.Response, error)
}

func newReplayRequestID() (string, error) {
	random := make([]byte, 16)
	if _, err := rand.Read(random); err != nil {
		return "", fmt.Errorf("generate replay request ID: %w", err)
	}
	return "replay-" + hex.EncodeToString(random), nil
}

func replayNormalizeForEndpoint(body []byte, endpoint string) ([]byte, []string, error) {
	switch endpoint {
	case "/v1/chat/completions", "/v1/completions", "/v1/embeddings":
	default:
		return nil, nil, fmt.Errorf("stored request endpoint is not replayable: %q", endpoint)
	}
	var normalized map[string]any
	if err := json.Unmarshal(body, &normalized); err != nil {
		return nil, nil, fmt.Errorf("captured request is not a JSON object: %w", err)
	}
	transformations := []string{}
	if stream, present := normalized["stream"]; !present || stream != false {
		transformations = append(transformations, "stream_forced_false")
	}
	normalized["stream"] = false
	stripped := false
	for _, key := range []string{"api_key", "apiKey", "authorization", "Authorization", "password"} {
		if _, present := normalized[key]; present {
			delete(normalized, key)
			stripped = true
		}
	}
	if stripped {
		transformations = append(transformations, "credentials_stripped")
	}
	output, err := json.Marshal(normalized)
	if err != nil {
		return nil, nil, fmt.Errorf("normalize replay request: %w", err)
	}
	return output, transformations, nil
}

func executeReplay(ctx context.Context, executor ReplayExecutor, original insights.RequestEvidence,
	body []byte, request ReplayRequest, newRequestID string, now func() time.Time) (*ReplayResponse, error) {
	endpoint := original.Endpoint
	if parsed, parseErr := url.Parse(endpoint); parseErr == nil && parsed.IsAbs() {
		endpoint = parsed.Path
	}
	normalized, transformations, err := replayNormalizeForEndpoint(body, endpoint)
	if err != nil {
		return nil, err
	}
	timeoutMS := request.ClientTimeoutMS
	if timeoutMS == 0 {
		timeoutMS = int(replayTimeout / time.Millisecond)
	}
	if timeoutMS < 1000 {
		return nil, fmt.Errorf("client_timeout_ms must be at least 1000")
	}
	if timeoutMS > int(replayTimeout/time.Millisecond) {
		timeoutMS = int(replayTimeout / time.Millisecond)
	}
	started := now()
	result := &ReplayResponse{ReplayID: newRequestID, OriginalRequestID: original.OriginalRequestID,
		NewRequestID: newRequestID, Endpoint: endpoint, StartedAt: started,
		Transformations: transformations, EffectiveTimeoutMS: timeoutMS}
	if err := ctx.Err(); err != nil {
		result.Outcome = "client_disconnected"
		result.FinishedAt = now()
		return result, nil
	}
	replayContext, cancel := context.WithDeadline(ctx, started.Add(time.Duration(timeoutMS)*time.Millisecond))
	defer cancel()
	req, err := http.NewRequestWithContext(replayContext, http.MethodPost, original.Endpoint, bytes.NewReader(normalized))
	if err != nil {
		return nil, fmt.Errorf("create replay request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer replay-master-key")
	req.Header.Set("X-Request-ID", newRequestID)
	req.Header.Set("X-Fusion-Replay-Original-Request-ID", original.OriginalRequestID)
	req.Header.Set("X-Fusion-Replay-ID", newRequestID)
	middleware.MarkServerReplay(req)
	response, err := executor.Do(req)
	if err != nil {
		if ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			result.Outcome = "client_disconnected"
			result.FinishedAt = now()
			slog.Warn("replay browser disconnected; upstream work may have continued",
				"original_request_id", original.OriginalRequestID, "new_request_id", newRequestID)
			return result, nil
		}
		return nil, fmt.Errorf("replay upstream request: %w", err)
	}
	defer response.Body.Close()
	result.Status = response.StatusCode
	if response.Header.Get("X-Request-ID") != newRequestID {
		result.Outcome = "correlation_failed"
		result.FinishedAt = now()
		return result, nil
	}
	responseBody, err := io.ReadAll(io.LimitReader(response.Body, replayMaxBody+1))
	if err != nil {
		return nil, fmt.Errorf("read replay response: %w", err)
	}
	result.FinishedAt = now()
	if ctx.Err() != nil {
		result.Outcome = "client_disconnected"
		slog.Warn("replay browser disconnected; upstream work may have continued",
			"original_request_id", original.OriginalRequestID, "new_request_id", newRequestID)
		return result, nil
	}
	if len(responseBody) > replayMaxBody {
		result.Outcome = "response_too_large"
		return result, nil
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		result.Outcome = "upstream_error"
		return result, nil
	}
	if !json.Valid(responseBody) {
		result.Outcome = "invalid_upstream_response"
		return result, nil
	}
	result.Outcome = "completed"
	result.Response = json.RawMessage(responseBody)
	return result, nil
}

func replayHandlerTarget(original insights.RequestEvidence) (insights.RequestEvidence, error) {
	if _, _, err := replayNormalizeForEndpoint([]byte(`{}`), original.Endpoint); err != nil {
		return insights.RequestEvidence{}, err
	}
	snap := config.GetSnapshot()
	host := snap.Config.Server.Host
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	original.Endpoint = "http://" + host + ":" + strconv.Itoa(snap.Config.Server.Port) + original.Endpoint
	return original, nil
}

type replayHandlerExecutor struct {
	client    *http.Client
	masterKey string
}

func (e replayHandlerExecutor) Do(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.Header = req.Header.Clone()
	clone.Header.Set("Authorization", "Bearer "+e.masterKey)
	return e.client.Do(clone)
}

func executeReplayHandler(ctx context.Context, executor ReplayExecutor, original insights.RequestEvidence,
	body []byte, request ReplayRequest) (int, *ReplayResponse, error) {
	if !request.ConfirmLive {
		return http.StatusBadRequest, nil, nil
	}
	if request.ClientTimeoutMS > 0 && request.ClientTimeoutMS < 1000 {
		return http.StatusBadRequest, nil, nil
	}
	if len(body) > replayMaxBody {
		return http.StatusRequestEntityTooLarge, nil, nil
	}
	if _, _, err := replayNormalizeForEndpoint(body, original.Endpoint); err != nil {
		if strings.Contains(err.Error(), "stored request endpoint") {
			return http.StatusUnprocessableEntity, nil, nil
		}
		return http.StatusUnprocessableEntity, nil, nil
	}
	id, err := newReplayRequestID()
	if err != nil {
		return http.StatusInternalServerError, nil, err
	}
	response, err := executeReplay(ctx, executor, original, body, request, id, time.Now)
	if err != nil {
		return http.StatusBadGateway, nil, err
	}
	return http.StatusOK, response, nil
}

func (h *Handler) handleInsightsLogReplay(w http.ResponseWriter, r *http.Request, id string) {
	if h.insights == nil {
		h.insightsUnavailable(w)
		return
	}
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var request ReplayRequest
	decoder := json.NewDecoder(io.LimitReader(r.Body, 64<<10))
	if err := decoder.Decode(&request); err != nil || !request.ConfirmLive {
		writeError(w, http.StatusBadRequest, "confirm_live:true is required for live replay")
		return
	}
	if request.ClientTimeoutMS > 0 && request.ClientTimeoutMS < 1000 {
		writeError(w, http.StatusBadRequest, "client_timeout_ms must be at least 1000")
		return
	}
	evidence, body, err := h.insights.ReplayEvidence(r.Context(), id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, insights.ErrReplayEvidenceUnavailable) {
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
	if _, _, err := replayNormalizeForEndpoint(body, evidence.Endpoint); err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	snap := config.GetSnapshot()
	masterKey := snap.Config.Auth.MasterKey
	if masterKey == "" {
		writeError(w, http.StatusServiceUnavailable, "no master key configured for replay auth")
		return
	}
	target, err := replayHandlerTarget(evidence)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	parsedTarget, err := url.Parse(target.Endpoint)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "invalid replay loopback target")
		return
	}
	timeoutMS := request.ClientTimeoutMS
	if timeoutMS == 0 || timeoutMS > int(replayTimeout/time.Millisecond) {
		timeoutMS = int(replayTimeout / time.Millisecond)
	}
	executor := replayHandlerExecutor{masterKey: masterKey, client: &http.Client{
		Timeout:   time.Duration(timeoutMS) * time.Millisecond,
		Transport: httpx.TransportForBackend(config.BackendConfig{BaseURL: parsedTarget.Scheme + "://" + parsedTarget.Host}),
	}}
	newRequestID, err := newReplayRequestID()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not generate replay correlation ID")
		return
	}
	actor := "admin"
	if claims := GetAdminClaims(r.Context()); claims != nil && claims.Username != "" {
		actor = claims.Username
	}
	result, err := executeReplay(r.Context(), executor, target, body, request, newRequestID, time.Now)
	if err != nil {
		slog.Warn("replay loopback request failed", "original_request_id", evidence.OriginalRequestID,
			"new_request_id", newRequestID, "error", err)
		writeError(w, http.StatusBadGateway, "replay request failed")
		return
	}
	h.writeReplayResult(w, r, result, actor)
}

func (h *Handler) writeReplayResult(w http.ResponseWriter, r *http.Request, result *ReplayResponse, actor string) {
	h.auditEvent("info", "log_replayed", map[string]any{
		"original_request_id": result.OriginalRequestID, "new_request_id": result.NewRequestID,
		"outcome": result.Outcome, "endpoint": result.Endpoint, "actor": actor,
	})
	slog.Info("log replay finished", "original_request_id", result.OriginalRequestID,
		"new_request_id", result.NewRequestID, "endpoint", result.Endpoint, "outcome", result.Outcome, "actor", actor)
	if result.Outcome == "client_disconnected" {
		slog.Warn("replay result has uncertain upstream completion", "new_request_id", result.NewRequestID)
	}
	writeJSON(w, http.StatusOK, result)
}
