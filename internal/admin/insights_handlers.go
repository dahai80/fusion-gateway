package admin

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/fusion-gateway/fusion-gateway/internal/insights"
)

// SetInsightsService wires the PG-backed insights query service (P3). Called
// after NewHandler when persistence is enabled; nil (default) means the
// insights endpoints answer 503 with a clear reason.
func (h *Handler) SetInsightsService(svc *insights.Service) {
	h.insights = svc
	if svc != nil {
		slog.Info("insights service attached to admin handler")
	}
}

// InsightsAvailable reports whether the PG read layer is attached. The admin
// handler is built inside Server.Start, so a service wired between New and
// Start has no handler yet — Server re-applies it in Start and this predicate
// is what the wiring regression test asserts on.
func (h *Handler) InsightsAvailable() bool {
	return h.insights != nil
}

func (h *Handler) insightsUnavailable(w http.ResponseWriter) {
	insights.WriteInsightsError(w, insights.ErrPersistenceUnavailable)
}

func insightsBadRequest(w http.ResponseWriter, message string) {
	writeInsightsHandlerError(w, fmt.Errorf("%w: %s", insights.ErrInvalidInvestigation, message))
}

func writeInsightsHandlerError(w http.ResponseWriter, err error) {
	slog.Warn("insights handler query failed", "error", err)
	insights.WriteInsightsError(w, err)
}

// handleInsightsLatency — GET /admin/api/insights/latency
// Params: from,to (RFC3339, default 24h), granularity (minute|hour|day),
// backend, model, project_id.
func (h *Handler) handleInsightsLatency(w http.ResponseWriter, r *http.Request) {
	if h.insights == nil {
		h.insightsUnavailable(w)
		return
	}
	q := r.URL.Query()
	investigation, unsupported, err := investigationFromValues(q, insights.PopulationGeneration)
	if err != nil {
		slog.Warn("invalid latency investigation", "error", err)
		writeInsightsHandlerError(w, err)
		return
	}
	if len(unsupported) > 0 {
		slog.Info("latency investigation contains Explorer-only filters", "filters", strings.Join(unsupported, ","))
	}
	resp, err := h.insights.Latency(r.Context(),
		investigation.Window.From, investigation.Window.To, investigation.Window.Granularity,
		investigation.Filters.Backend, investigation.Filters.Model, investigation.Filters.ProjectID, investigation.Window.Timezone)
	if err != nil {
		slog.Warn("insights latency query failed", "error", err)
		writeInsightsHandlerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleInsightsTimeline — GET /admin/api/insights/timeline (§15.2)
// Four-track overlay: request volume + errors (fg_request_logs), breaker
// events (fg_gateway_events), hardware memory ratios (fg_hw_samples).
// Params: from,to (RFC3339, default 24h), granularity (minute|hour|day).
func (h *Handler) handleInsightsTimeline(w http.ResponseWriter, r *http.Request) {
	if h.insights == nil {
		h.insightsUnavailable(w)
		return
	}
	q := r.URL.Query()
	investigation, unsupported, err := investigationFromValues(q, insights.PopulationAllRequests)
	if err != nil {
		slog.Warn("invalid timeline investigation", "error", err)
		writeInsightsHandlerError(w, err)
		return
	}
	if len(unsupported) > 0 {
		slog.Info("timeline investigation contains request-only filters", "filters", strings.Join(unsupported, ","))
	}
	resp, err := h.insights.Timeline(r.Context(),
		investigation.Window.From, investigation.Window.To, investigation.Window.Granularity, investigation.Window.Timezone)
	if err != nil {
		slog.Warn("insights timeline query failed", "error", err)
		writeInsightsHandlerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleInsightsOverview — GET /admin/api/insights/overview (#421)
// Persistent Dashboard rollup: KPI totals, latency percentiles, gateway
// cache hit rates, top models/backends, trend series.
// Params: from,to (RFC3339, default 24h), granularity (minute|hour|day),
// scope (llm default | all — raw audit view).
func (h *Handler) handleInsightsOverview(w http.ResponseWriter, r *http.Request) {
	if h.insights == nil {
		h.insightsUnavailable(w)
		return
	}
	q := r.URL.Query()
	resp, err := h.insights.Overview(r.Context(),
		q.Get("from"), q.Get("to"), q.Get("granularity"), q.Get("scope"), q.Get("timezone"))
	if err != nil {
		writeInsightsHandlerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleInsightsErrors — GET /admin/api/insights/errors (#564)
// PG error aggregation (replaces the deprecated in-memory analytics/errors
// surface): endpoint × status_code × message groups, count desc.
// Params: from,to (RFC3339, default 24h), scope (llm|all), limit (20, 100).
func (h *Handler) handleInsightsErrors(w http.ResponseWriter, r *http.Request) {
	if h.insights == nil {
		h.insightsUnavailable(w)
		return
	}
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	rows, err := h.insights.ErrorBreakdown(r.Context(),
		q.Get("from"), q.Get("to"), q.Get("scope"), limit)
	if err != nil {
		slog.Warn("insights error breakdown failed", "error", err)
		writeInsightsHandlerError(w, err)
		return
	}
	meta, err := h.insights.WindowMetadata(r.Context(), q.Get("from"), q.Get("to"), q.Get("scope"), "", len(rows), "errors")
	if err != nil {
		slog.Warn("insights error metadata failed", "error", err)
		writeInsightsHandlerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"errors": rows, "total": len(rows), "meta": meta})
}

// handleInsightsSpend — GET /admin/api/insights/spend (#564)
// Per-API-key spend (priced at read time from pricing.model_pricing).
// Params: from,to (RFC3339, default 24h), scope (llm|all), limit (20, 100).
func (h *Handler) handleInsightsSpend(w http.ResponseWriter, r *http.Request) {
	if h.insights == nil {
		h.insightsUnavailable(w)
		return
	}
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	rows, err := h.insights.SpendByKey(r.Context(),
		q.Get("from"), q.Get("to"), q.Get("scope"), limit)
	if err != nil {
		slog.Warn("insights spend query failed", "error", err)
		writeInsightsHandlerError(w, err)
		return
	}
	meta, err := h.insights.WindowMetadata(r.Context(), q.Get("from"), q.Get("to"), q.Get("scope"), "", len(rows), "spend")
	if err != nil {
		slog.Warn("insights spend metadata failed", "error", err)
		writeInsightsHandlerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"spend": rows, "total": len(rows), "meta": meta})
}

// handleInsightsSummary — GET /admin/api/insights/summary (#564 P2)
// Portkey-style any-dimension group-by: requests/errors/success/tokens/
// priced-cost/p95 per group. Params: from,to, group_by (model|backend|
// endpoint|api_key_name|scenario), scope (llm|all), limit.
func (h *Handler) handleInsightsSummary(w http.ResponseWriter, r *http.Request) {
	if h.insights == nil {
		h.insightsUnavailable(w)
		return
	}
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	rows, err := h.insights.Summary(r.Context(),
		q.Get("from"), q.Get("to"), q.Get("group_by"), q.Get("scope"), limit)
	if err != nil {
		slog.Warn("insights summary query failed", "error", err)
		writeInsightsHandlerError(w, err)
		return
	}
	meta, err := h.insights.WindowMetadata(r.Context(), q.Get("from"), q.Get("to"), q.Get("scope"), q.Get("group_by"), len(rows), "summary")
	if err != nil {
		slog.Warn("insights summary metadata failed", "error", err)
		writeInsightsHandlerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"summary": rows, "total": len(rows), "group_by": q.Get("group_by"), "meta": meta})
}

// handleInsightsRescued — GET /admin/api/insights/rescued (#564 P2)
// Gateway strategy interventions: breaker trips + cloud-overflow cooldowns.
// Params: from,to.
func (h *Handler) handleInsightsRescued(w http.ResponseWriter, r *http.Request) {
	if h.insights == nil {
		h.insightsUnavailable(w)
		return
	}
	q := r.URL.Query()
	counts, err := h.insights.Rescued(r.Context(), q.Get("from"), q.Get("to"))
	if err != nil {
		slog.Warn("insights rescued query failed", "error", err)
		writeInsightsHandlerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, counts)
}

// handleInsightsCompare — GET /admin/api/insights/compare
// Params: from,to,project_id, input_min,input_max (prompt-length bucket,
// <=0 unbounded), overlap=true (only hourly buckets where every group has
// traffic — AC5 shared-load fairness).
func (h *Handler) handleInsightsCompare(w http.ResponseWriter, r *http.Request) {
	if h.insights == nil {
		h.insightsUnavailable(w)
		return
	}
	q := r.URL.Query()
	inputMin, _ := strconv.Atoi(q.Get("input_min"))
	inputMax, _ := strconv.Atoi(q.Get("input_max"))
	overlap := q.Get("overlap") == "true" || q.Get("overlap") == "1"
	resp, err := h.insights.Compare(r.Context(),
		q.Get("from"), q.Get("to"), q.Get("project_id"), inputMin, inputMax, overlap)
	if err != nil {
		slog.Warn("insights compare query failed", "error", err)
		writeInsightsHandlerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func investigationFromValues(query url.Values, population insights.Population) (insights.Investigation, []string, error) {
	optionalBool := func(name string) (*bool, error) {
		raw := query.Get(name)
		if raw == "" {
			return nil, nil
		}
		value, err := strconv.ParseBool(raw)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid %s", insights.ErrInvalidInvestigation, name)
		}
		return &value, nil
	}
	isStream, err := optionalBool("is_stream")
	if err != nil {
		return insights.Investigation{}, nil, fmt.Errorf("%w: %v", insights.ErrInvalidInvestigation, err)
	}
	isSuccess, err := optionalBool("is_success")
	if err != nil {
		return insights.Investigation{}, nil, fmt.Errorf("%w: %v", insights.ErrInvalidInvestigation, err)
	}
	investigation, err := insights.ParseInvestigation(insights.Investigation{
		Window: insights.InvestigationWindow{
			From: query.Get("from"), To: query.Get("to"), Timezone: query.Get("timezone"), Granularity: query.Get("granularity"),
		},
		Population: population,
		Filters: insights.InvestigationFilters{
			ProjectID: query.Get("project_id"), Backend: query.Get("backend"), BackendType: query.Get("backend_type"),
			Model: query.Get("model"), Endpoint: query.Get("endpoint"), Scenario: query.Get("scenario"),
			IsStream: isStream, IsSuccess: isSuccess,
		},
		AggregationVersion: "v1",
	}, time.Now())
	if err != nil {
		return insights.Investigation{}, nil, fmt.Errorf("%w: %v", insights.ErrInvalidInvestigation, err)
	}
	unsupported := map[string]bool{}
	for _, name := range strings.Split(query.Get("unsupported_filters"), ",") {
		if name != "" {
			unsupported[name] = true
		}
	}
	for _, name := range []string{"is_stream", "is_success"} {
		if unsupported[name] {
			switch name {
			case "is_stream":
				investigation.Filters.IsStream = nil
			case "is_success":
				investigation.Filters.IsSuccess = nil
			}
		}
	}
	declared := make([]string, 0, len(unsupported))
	for _, name := range []string{"project_id", "backend", "backend_type", "model", "endpoint", "scenario", "is_stream", "is_success"} {
		if unsupported[name] {
			declared = append(declared, name)
		}
	}
	return investigation, declared, nil
}

func investigationSearchQuery(raw map[string]any) (insights.SearchQuery, error) {
	encoded, err := json.Marshal(raw)
	if err != nil {
		return insights.SearchQuery{}, fmt.Errorf("invalid investigation search: %w", err)
	}
	var sq insights.SearchQuery
	if err := json.Unmarshal(encoded, &sq); err != nil {
		return insights.SearchQuery{}, fmt.Errorf("invalid investigation search: %w", err)
	}
	investigation, err := insights.ParseInvestigation(insights.Investigation{
		Window: insights.InvestigationWindow{
			From: sq.From, To: sq.To, Timezone: sq.Timezone, Granularity: sq.Granularity,
		},
		Population: sq.Population,
		Filters: insights.InvestigationFilters{
			ProjectID: sq.ProjectID, Backend: sq.Backend, BackendType: sq.BackendType,
			Model: sq.Model, Endpoint: sq.Endpoint, Scenario: sq.Scenario,
			IsStream: sq.IsStream, IsSuccess: sq.IsSuccess,
		},
	}, time.Now())
	if err != nil {
		return insights.SearchQuery{}, err
	}
	if investigation.Population != insights.PopulationAllRequests && investigation.Filters.Endpoint != "" && !isGenerationEndpoint(investigation.Filters.Endpoint) {
		return insights.SearchQuery{}, fmt.Errorf("endpoint %q is outside the %s population", investigation.Filters.Endpoint, investigation.Population)
	}
	if investigation.Population == insights.PopulationStreamingGeneration && investigation.Filters.IsStream != nil && !*investigation.Filters.IsStream {
		return insights.SearchQuery{}, fmt.Errorf("streaming_generation requires is_stream=true or no stream filter")
	}
	if investigation.Population == insights.PopulationGenerationWithTTFT && investigation.Filters.IsSuccess != nil && !*investigation.Filters.IsSuccess {
		return insights.SearchQuery{}, fmt.Errorf("generation_with_ttft supports successful requests only")
	}
	return sq, nil
}

func isGenerationEndpoint(endpoint string) bool {
	switch endpoint {
	case "/v1/chat/completions", "/v1/completions", "/v1/embeddings", "/v1/messages", "/v1/rerank":
		return true
	default:
		return strings.HasPrefix(endpoint, "/v1/images/") || strings.HasPrefix(endpoint, "/v1/audio/")
	}
}

func (h *Handler) handleInsightsSLO(w http.ResponseWriter, r *http.Request) {
	if h.insights == nil {
		h.insightsUnavailable(w)
		return
	}
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "SLO attainment requires POST")
		return
	}
	var investigation insights.Investigation
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&investigation); err != nil {
		writeInsightsHandlerError(w, fmt.Errorf("%w: invalid SLO investigation body", insights.ErrInvalidInvestigation))
		return
	}
	response, err := h.insights.SLO(r.Context(), investigation)
	if err != nil {
		writeInsightsHandlerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, response)
}

// handleInsightsLogSearch — POST /admin/api/insights/logs/search
// Explorer DSL (plan §8): POST because the filter set is too rich for query
// params.
func (h *Handler) handleInsightsLogSearch(w http.ResponseWriter, r *http.Request) {
	if h.insights == nil {
		h.insightsUnavailable(w)
		return
	}
	var raw map[string]any
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&raw); err != nil {
		writeInsightsHandlerError(w, fmt.Errorf("%w: invalid search body", insights.ErrInvalidInvestigation))
		return
	}
	sq, err := investigationSearchQuery(raw)
	if err != nil {
		writeInsightsHandlerError(w, fmt.Errorf("%w: %v", insights.ErrInvalidInvestigation, err))
		return
	}
	resp, err := h.insights.Search(r.Context(), sq)
	if err != nil {
		writeInsightsHandlerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleInsightsLogPayload — GET /admin/api/insights/logs/{id}/payload
// Single-row fetch; list queries never join payloads (plan §8 guard). Each
// successful fetch lands a payload_queried audit row — sensitive-body access
// must leave an operator trail (plan §15.5).
func (h *Handler) handleInsightsLogPayload(w http.ResponseWriter, r *http.Request) {
	if h.insights == nil {
		h.insightsUnavailable(w)
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/admin/api/insights/logs/")
	if strings.HasSuffix(rest, "/replay") {
		id := strings.TrimSuffix(rest, "/replay")
		if id == "" {
			insightsBadRequest(w, "missing log id")
			return
		}
		h.handleInsightsLogReplay(w, r, id)
		return
	}
	if strings.HasSuffix(rest, "/chunks") {
		id := strings.TrimSuffix(rest, "/chunks")
		if id == "" {
			insightsBadRequest(w, "missing log id")
			return
		}
		h.handleInsightsLogChunks(w, r, id)
		return
	}
	id := strings.TrimSuffix(rest, "/payload")
	if id == "" {
		insightsBadRequest(w, "missing log id")
		return
	}
	resp, err := h.insights.Payload(r.Context(), id)
	if err != nil {
		slog.Warn("insights payload fetch failed", "id", id, "error", err)
		writeInsightsHandlerError(w, err)
		return
	}
	actor := "admin"
	if claims := GetAdminClaims(r.Context()); claims != nil && claims.Username != "" {
		actor = claims.Username
	}
	h.auditEvent("info", "payload_queried", map[string]any{
		"id": id, "by": actor,
	})
	writeJSON(w, http.StatusOK, resp)
}

// handleInsightsLogChunks — GET /admin/api/insights/logs/{id}/chunks (G10).
// Per-chunk stream timings from fg_stream_chunks; an empty list means chunk
// capture was off for that request (Explorer renders the tab gray), not an
// error.
func (h *Handler) handleInsightsLogChunks(w http.ResponseWriter, r *http.Request, id string) {
	if h.insights == nil {
		h.insightsUnavailable(w)
		return
	}
	rows, err := h.insights.StreamChunks(r.Context(), id)
	if err != nil {
		slog.Warn("insights stream chunks fetch failed", "id", id, "error", err)
		writeInsightsHandlerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id, "chunks": rows})
}

// handlePersistenceTest — POST /admin/api/persistence/test
// Verifies the read pool is live (admin Settings page, plan §8).
func (h *Handler) handlePersistenceTest(w http.ResponseWriter, r *http.Request) {
	if h.insights == nil {
		h.insightsUnavailable(w)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	if err := h.insights.Ping(ctx); err != nil {
		slog.Warn("insights persistence test failed", "error", err)
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleInsightsEvents — GET /admin/api/events (plan §15.5)
// Structured gateway lifecycle stream. Params: level, event, limit.
func (h *Handler) handleInsightsEvents(w http.ResponseWriter, r *http.Request) {
	if h.insights == nil {
		h.insightsUnavailable(w)
		return
	}
	q := r.URL.Query()
	limit := 0
	if v, err := strconv.Atoi(q.Get("limit")); err == nil {
		limit = v
	}
	response, err := h.insights.EventsResponse(r.Context(), q.Get("level"), q.Get("event"), limit)
	if err != nil {
		slog.Warn("insights events query failed", "error", err)
		writeInsightsHandlerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, response)
}

// handleInsightsHWSamples — GET /admin/api/insights/hw-samples
// Hardware snapshot series for the dashboard HW overlay (plan §14).
// Params: from, to, timezone, granularity, limit.
func (h *Handler) handleInsightsHWSamples(w http.ResponseWriter, r *http.Request) {
	if h.insights == nil {
		h.insightsUnavailable(w)
		return
	}
	q := r.URL.Query()
	investigation, _, err := investigationFromValues(q, insights.PopulationAllRequests)
	if err != nil {
		slog.Warn("invalid hardware investigation", "error", err)
		writeInsightsHandlerError(w, err)
		return
	}
	limit := 0
	if v, err := strconv.Atoi(q.Get("limit")); err == nil {
		limit = v
	}
	response, err := h.insights.HWSamplesForInvestigation(r.Context(), investigation, limit)
	if err != nil {
		writeInsightsHandlerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, response)
}

// handleInsightsSpecSamples — GET /admin/api/insights/spec (#752 R3)
// Speculative-decode telemetry series (dspark_serve_/inkling2_serve_) from
// the hardware sampler, so local-spec effectiveness is visible next to
// cloud costs. Params: limit (default 60, cap 720).
func (h *Handler) handleInsightsSpecSamples(w http.ResponseWriter, r *http.Request) {
	if h.insights == nil {
		h.insightsUnavailable(w)
		return
	}
	limit := 0
	if v, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil {
		limit = v
	}
	samples, err := h.insights.SpecSamples(r.Context(), limit)
	if err != nil {
		slog.Warn("insights spec samples query failed", "error", err)
		writeInsightsHandlerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"samples": samples, "total": len(samples)})
}

// handleInsightsExport accepts the exact absolute investigation over POST.
// GET window_hours remains a compatibility adapter over the same exporter.
func (h *Handler) handleInsightsExport(w http.ResponseWriter, r *http.Request) {
	if h.insights == nil {
		h.insightsUnavailable(w)
		return
	}
	var request insights.ExportRequest
	switch r.Method {
	case http.MethodPost:
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&request); err != nil {
			insights.WriteInsightsError(w, fmt.Errorf("%w: invalid export body", insights.ErrInvalidInvestigation))
			return
		}
	case http.MethodGet:
		q := r.URL.Query()
		windowHours := 24
		if raw := q.Get("window_hours"); raw != "" {
			parsed, err := strconv.Atoi(raw)
			if err != nil || parsed <= 0 || parsed > 720 {
				insights.WriteInsightsError(w, fmt.Errorf("%w: window_hours must be between 1 and 720", insights.ErrInvalidInvestigation))
				return
			}
			windowHours = parsed
		}
		if raw := q.Get("limit"); raw != "" {
			parsed, err := strconv.Atoi(raw)
			if err != nil {
				insights.WriteInsightsError(w, fmt.Errorf("%w: invalid export limit", insights.ErrInvalidInvestigation))
				return
			}
			request.Limit = parsed
		}
		to := time.Now().UTC().Truncate(time.Second)
		request.CompatibilityLimitations = []string{"legacy_window_hours_compatibility"}
		request.Investigation = insights.Investigation{
			Window: insights.InvestigationWindow{
				From: to.Add(-time.Duration(windowHours) * time.Hour).Format(time.RFC3339),
				To:   to.Format(time.RFC3339), Timezone: "UTC", Granularity: "hour",
			},
			Population: insights.PopulationAllRequests, AggregationVersion: "v1",
		}
	default:
		insights.WriteInsightsError(w, &insights.InsightsHTTPError{Status: http.StatusMethodNotAllowed, Code: "method_not_allowed", Message: "export requires GET or POST"})
		return
	}
	stream := &countingResponseWriter{ResponseWriter: w}
	err := h.insights.ExportInvestigation(r.Context(), stream, request)
	if stream.wroteHeader {
		if err != nil {
			slog.Error("insights export failed after stream commitment", "error", err)
		}
		return
	}
	if err != nil {
		w.Header().Del("Content-Type")
		w.Header().Del("Content-Disposition")
		writeInsightsHandlerError(w, err)
		return
	}
	slog.Info("insights export completed", "method", r.Method, "limit", request.Limit)
}

type countingResponseWriter struct {
	http.ResponseWriter
	wroteHeader bool
}

func (w *countingResponseWriter) WriteHeader(status int) {
	w.wroteHeader = true
	w.ResponseWriter.WriteHeader(status)
}

func (w *countingResponseWriter) Write(data []byte) (int, error) {
	w.wroteHeader = true
	return w.ResponseWriter.Write(data)
}

// SetEventRecorder wires the fg_gateway_events audit sink for anomaly
// lifecycle mutations (ack/mute must leave an operator trail, plan §15.5).
// *pg.Sink satisfies insights.EventRecorder; nil (default) skips auditing.
func (h *Handler) SetEventRecorder(rec insights.EventRecorder) {
	h.eventRecorder = rec
}

// auditEvent records an admin mutation. Best-effort: a broken event sink must
// not fail the mutation itself.
func (h *Handler) auditEvent(level, event string, detail map[string]any) {
	if h.eventRecorder == nil {
		return
	}
	h.eventRecorder.RecordEvent(level, event, detail)
}

// handleAnomaliesList — GET /admin/api/anomalies (plan §15.5)
// Params: status (open|acked|muted), kind, backend, limit (default 100, cap 500).
func (h *Handler) handleAnomaliesList(w http.ResponseWriter, r *http.Request) {
	if h.insights == nil {
		h.insightsUnavailable(w)
		return
	}
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	q := r.URL.Query()
	investigation, unsupported, err := investigationFromValues(q, insights.PopulationAllRequests)
	if err != nil {
		slog.Warn("invalid anomaly investigation", "error", err)
		writeInsightsHandlerError(w, err)
		return
	}
	if len(unsupported) > 0 {
		slog.Info("anomaly investigation contains unsupported filters", "filters", strings.Join(unsupported, ","))
	}
	limit := 0
	if v, err := strconv.Atoi(q.Get("limit")); err == nil {
		limit = v
	}
	resp, err := h.insights.AnomaliesForInvestigation(r.Context(), insights.AnomalyQuery{
		Investigation: investigation, Status: q.Get("status"), Kind: q.Get("kind"),
		Backend: investigation.Filters.Backend, Limit: limit,
	})
	if err != nil {
		writeInsightsHandlerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleAnomalyByID — POST /admin/api/anomalies/{id}/ack | /{id}/mute
// ack body {"by": "..."}; mute body {"days": 7} (default 7, cap 90).
// Both land an fg_gateway_events audit row.
func (h *Handler) handleAnomalyByID(w http.ResponseWriter, r *http.Request) {
	if h.insights == nil {
		h.insightsUnavailable(w)
		return
	}
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/admin/api/anomalies/")
	parts := strings.Split(rest, "/")
	if len(parts) != 2 || parts[0] == "" {
		writeError(w, http.StatusBadRequest, "expected /admin/api/anomalies/{id}/ack or /mute")
		return
	}
	id, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, "invalid anomaly id")
		return
	}
	actor := "admin"
	if claims := GetAdminClaims(r.Context()); claims != nil && claims.Username != "" {
		actor = claims.Username
	}
	switch parts[1] {
	case "ack":
		var req struct {
			By string `json:"by"`
		}
		if r.Body != nil {
			if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil && err.Error() != "EOF" {
				writeError(w, http.StatusBadRequest, "invalid body: "+err.Error())
				return
			}
		}
		if req.By != "" {
			actor = req.By
		}
		a, err := h.insights.AckAnomaly(r.Context(), id, actor)
		if err != nil {
			slog.Warn("anomaly ack failed", "id", id, "error", err)
			writeInsightsHandlerError(w, err)
			return
		}
		h.auditEvent("info", "anomaly_acked", map[string]any{
			"id": id, "kind": a.Kind, "backend": a.Backend, "by": actor,
		})
		writeJSON(w, http.StatusOK, a)
	case "mute":
		var req struct {
			Days int `json:"days"`
		}
		if r.Body != nil {
			if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil && err.Error() != "EOF" {
				writeError(w, http.StatusBadRequest, "invalid body: "+err.Error())
				return
			}
		}
		days := req.Days
		if days <= 0 {
			days = 7
		}
		if days > 90 {
			days = 90
		}
		until := time.Now().UTC().AddDate(0, 0, days)
		a, err := h.insights.MuteAnomaly(r.Context(), id, until)
		if err != nil {
			slog.Warn("anomaly mute failed", "id", id, "error", err)
			writeInsightsHandlerError(w, err)
			return
		}
		h.auditEvent("info", "anomaly_muted", map[string]any{
			"id": id, "kind": a.Kind, "backend": a.Backend,
			"days": days, "muted_until": until.Format(time.RFC3339),
		})
		writeJSON(w, http.StatusOK, a)
	default:
		writeError(w, http.StatusBadRequest, "unknown action: "+parts[1])
	}
}

// handleOptimizationFindingsList — GET /admin/api/optimization/findings
// (plan §15.5). Params: status (new|applied|dismissed), rule, limit.
func (h *Handler) handleOptimizationFindingsList(w http.ResponseWriter, r *http.Request) {
	if h.insights == nil {
		h.insightsUnavailable(w)
		return
	}
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	q := r.URL.Query()
	investigation, unsupported, err := investigationFromValues(q, insights.PopulationGeneration)
	if err != nil {
		slog.Warn("invalid optimization investigation", "error", err)
		writeInsightsHandlerError(w, err)
		return
	}
	if len(unsupported) > 0 {
		slog.Info("optimization investigation contains unsupported filters", "filters", strings.Join(unsupported, ","))
	}
	limit := 0
	if v, err := strconv.Atoi(q.Get("limit")); err == nil {
		limit = v
	}
	resp, err := h.insights.FindingsForInvestigation(r.Context(), investigation, q.Get("status"), q.Get("rule"), limit)
	if err != nil {
		slog.Warn("optimization findings query failed", "error", err)
		writeInsightsHandlerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleOptimizationFindingByID — POST /admin/api/optimization/findings/{id}/apply
// or /{id}/dismiss (plan §15.5). Apply is only implemented for
// MIGRATE_TO_LOCAL: it prepends fusion-mlx to models.supply.<model> (existing
// entries survive as fallback), reloads the live snapshot, and only then
// stamps the finding applied. Other rules are advisory — the operator acts
// outside the gateway or dismisses.
func (h *Handler) handleOptimizationFindingByID(w http.ResponseWriter, r *http.Request) {
	if h.insights == nil {
		h.insightsUnavailable(w)
		return
	}
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/admin/api/optimization/findings/")
	parts := strings.Split(rest, "/")
	if len(parts) != 2 || parts[0] == "" {
		writeError(w, http.StatusBadRequest,
			"expected /admin/api/optimization/findings/{id}/apply or /dismiss")
		return
	}
	id, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, "invalid finding id")
		return
	}
	f, err := h.insights.FindingByID(r.Context(), id)
	if err != nil {
		writeInsightsHandlerError(w, err)
		return
	}
	actor := "admin"
	if claims := GetAdminClaims(r.Context()); claims != nil && claims.Username != "" {
		actor = claims.Username
	}
	switch parts[1] {
	case "apply":
		h.applyFinding(w, r, f, id, actor)
	case "dismiss":
		dismissed, err := h.insights.DismissFinding(r.Context(), id)
		if err != nil {
			slog.Warn("finding dismiss failed", "id", id, "error", err)
			writeError(w, http.StatusConflict, err.Error())
			return
		}
		h.auditEvent("info", "finding_dismissed", map[string]any{
			"id": id, "rule": f.Rule, "scope": json.RawMessage(f.Scope), "by": actor,
		})
		writeJSON(w, http.StatusOK, dismissed)
	default:
		writeError(w, http.StatusBadRequest, "unknown action: "+parts[1])
	}
}

// applyFinding executes the MIGRATE_TO_LOCAL config mutation. Config write
// first, DB stamp second — a failed reload leaves the finding at 'new' so
// the operator can retry instead of a phantom applied row.
func (h *Handler) applyFinding(w http.ResponseWriter, r *http.Request, f *insights.Finding, id int64, actor string) {
	if f.Rule != insights.RuleMigrateToLocal {
		writeError(w, http.StatusBadRequest,
			"rule "+f.Rule+" is advisory: no machine-applicable config mutation, use dismiss")
		return
	}
	if f.Status != "new" {
		writeError(w, http.StatusConflict, "finding already "+f.Status)
		return
	}
	var scope struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(f.Scope, &scope); err != nil || scope.Model == "" {
		writeError(w, http.StatusBadRequest, "finding scope has no model")
		return
	}
	model := scope.Model
	var supply []string
	if _, err := h.updateYAMLSection(func(doc map[string]interface{}) error {
		models := getOrCreateSection(doc, "models")
		supplySection := getOrCreateSection(models, "supply")
		supply = mergeSupply(supplySection[model], model)
		supplySection[model] = toIfaceSlice(supply)
		return nil
	}); err != nil {
		slog.Warn("finding apply config write failed", "id", id, "model", model, "error", err)
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	appliedCfg, _ := json.Marshal(map[string]any{
		"models.supply." + model: supply,
	})
	applied, err := h.insights.ApplyFinding(r.Context(), id, string(appliedCfg))
	if err != nil {
		// Config is live but the stamp failed — log loudly, do not roll back
		// (the supply entry is what the operator asked for; the row stays
		// 'new' and a retry converges).
		slog.Error("finding applied in config but DB stamp failed",
			"id", id, "model", model, "error", err)
		writeError(w, http.StatusInternalServerError,
			"config applied but finding stamp failed, retry apply to converge")
		return
	}
	h.auditEvent("info", "finding_applied", map[string]any{
		"id": id, "rule": f.Rule, "model": model,
		"supply": supply, "by": actor,
	})
	writeJSON(w, http.StatusOK, applied)
}

// handleReportsList — GET /admin/api/reports (plan §15.5)
// Params: period (daily|weekly), limit (default 50, cap 200). List rows omit
// content_md; the detail endpoint serves it.
func (h *Handler) handleReportsList(w http.ResponseWriter, r *http.Request) {
	if h.insights == nil {
		h.insightsUnavailable(w)
		return
	}
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	q := r.URL.Query()
	limit := 0
	if v, err := strconv.Atoi(q.Get("limit")); err == nil {
		limit = v
	}
	reports, err := h.insights.Reports(r.Context(), q.Get("period"), limit)
	if err != nil {
		slog.Warn("reports list query failed", "error", err)
		writeInsightsHandlerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"reports": reports, "total": len(reports)})
}

// handleReportByID — GET /admin/api/reports/{id} (plan §15.5). Serves the
// full row including content_md.
func (h *Handler) handleReportByID(w http.ResponseWriter, r *http.Request) {
	if h.insights == nil {
		h.insightsUnavailable(w)
		return
	}
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/admin/api/reports/")
	if rest == "" {
		writeError(w, http.StatusBadRequest, "missing report id")
		return
	}
	id, err := strconv.ParseInt(rest, 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, "invalid report id")
		return
	}
	rep, err := h.insights.ReportByID(r.Context(), id)
	if err != nil {
		slog.Warn("report fetch failed", "id", id, "error", err)
		writeInsightsHandlerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rep)
}

// handleReportGenerate — POST /admin/api/reports/generate
// Body {"period": "daily"|"weekly"} (default daily). Manual trigger for the
// operator: generates the last complete window now instead of waiting for
// the 08:00 worker tick. Idempotent — an existing report is returned as-is.
func (h *Handler) handleReportGenerate(w http.ResponseWriter, r *http.Request) {
	if h.insights == nil {
		h.insightsUnavailable(w)
		return
	}
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Period string `json:"period"`
	}
	if r.Body != nil {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil && err.Error() != "EOF" {
			writeError(w, http.StatusBadRequest, "invalid body: "+err.Error())
			return
		}
	}
	if req.Period == "" {
		req.Period = "daily"
	}
	rep, err := h.insights.GenerateReport(r.Context(), req.Period)
	if err != nil {
		slog.Warn("report generation failed", "period", req.Period, "error", err)
		writeInsightsHandlerError(w, err)
		return
	}
	// Same file copy the worker pass makes, so a forced report lands on disk
	// immediately (no-op when the reports worker never started).
	h.insights.WriteReportFile(rep)
	h.auditEvent("info", "report_generated", map[string]any{
		"period": rep.Period, "id": rep.ID, "by": "admin",
	})
	writeJSON(w, http.StatusOK, rep)
}

// toIfaceSlice converts []string to []interface{} for the YAML doc tree.
func toIfaceSlice(in []string) []interface{} {
	out := make([]interface{}, len(in))
	for i, s := range in {
		out[i] = s
	}
	return out
}

// mergeSupply builds the new models.supply list for a MIGRATE_TO_LOCAL apply:
// fusion-mlx first, then the model's existing entries (minus fusion-mlx) as
// fallback. A missing or non-list existing entry yields just fusion-mlx.
func mergeSupply(existing any, model string) []string {
	supply := []string{"fusion-mlx"}
	if list, ok := existing.([]interface{}); ok {
		for _, e := range list {
			if es, _ := e.(string); es != "" && es != "fusion-mlx" {
				supply = append(supply, es)
			}
		}
	}
	return supply
}
