// #755 flywheel correlation layer, admin read API. Read-only surfaces over
// the opt-in correlation store: daily aggregates (per model/tenant/day) for
// dashboards, raw rows by correlation id for the mining-job consumers
// (fusion-bench weekly distiller), and a recent-rows window feed. Records
// are metadata-only by construction — no prompt/completion body exists in
// the schema, so nothing needs scrubbing before export.
package admin

import (
    "log/slog"
    "net/http"
    "strconv"
    "strings"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/correlation"
)

// SetCorrelationStore wires the correlation store (called by main.go when
// correlation.enabled, and re-applied by Server.Start). Nil = endpoints
// answer 503.
func (h *Handler) SetCorrelationStore(st correlation.Store) {
    h.correlation = st
}

func (h *Handler) correlationUnavailable(w http.ResponseWriter) {
    writeError(w, http.StatusServiceUnavailable,
        "correlation store unavailable: correlation.enabled is off or no store configured")
}

// windowLimit parses common window_hours/limit query params with sane caps
// (window <= 720h, limit <= 100k) shared by the correlation endpoints.
func windowLimit(q map[string][]string) (time.Duration, int) {
    get := func(key string, def, max int) int {
        vals, ok := q[key]
        if !ok || len(vals) == 0 {
            return def
        }
        n, err := strconv.Atoi(strings.TrimSpace(vals[0]))
        if err != nil || n <= 0 {
            return def
        }
        if n > max {
            return max
        }
        return n
    }
    return time.Duration(get("window_hours", 168, 720)) * time.Hour,
        get("limit", 1000, 100000)
}

// handleCorrelationAggregate — GET /admin/api/correlation/aggregate
// Params: window_hours (default 168, cap 720). Rows roll up per
// (day, model, tenant): request counts, token totals, avg latency, errors.
func (h *Handler) handleCorrelationAggregate(w http.ResponseWriter, r *http.Request) {
    if h.correlation == nil {
        h.correlationUnavailable(w)
        return
    }
    window, _ := windowLimit(r.URL.Query())
    to := time.Now()
    from := to.Add(-window)
    rows, err := h.correlation.Aggregate(from, to)
    if err != nil {
        slog.Warn("correlation aggregate query failed", "error", err)
        writeError(w, http.StatusBadRequest, err.Error())
        return
    }
    writeJSON(w, http.StatusOK, map[string]any{
        "window_hours": int(window / time.Hour),
        "rows":         rows,
    })
}

// handleCorrelationRecord — GET /admin/api/correlation/records/{id}
// Raw metadata rows carrying the correlation id (one id can span retries or
// multi-turn calls). Feeds the mining job's join with editor outcome labels.
func (h *Handler) handleCorrelationRecord(w http.ResponseWriter, r *http.Request) {
    if h.correlation == nil {
        h.correlationUnavailable(w)
        return
    }
    id := strings.TrimPrefix(r.URL.Path, "/admin/api/correlation/records/")
    if id == "" {
        writeError(w, http.StatusBadRequest, "missing correlation id")
        return
    }
    _, limit := windowLimit(r.URL.Query())
    rows, err := h.correlation.GetByID(id, limit)
    if err != nil {
        slog.Warn("correlation record query failed", "error", err)
        writeError(w, http.StatusBadRequest, err.Error())
        return
    }
    writeJSON(w, http.StatusOK, map[string]any{
        "correlation_id": id,
        "rows":           rows,
    })
}

// handleCorrelationRecent — GET /admin/api/correlation/records
// Newest-first metadata rows inside the window; the weekly distiller's
// bulk feed. Same caps as the insights export.
func (h *Handler) handleCorrelationRecent(w http.ResponseWriter, r *http.Request) {
    if h.correlation == nil {
        h.correlationUnavailable(w)
        return
    }
    window, limit := windowLimit(r.URL.Query())
    rows, err := h.correlation.Recent(window, limit)
    if err != nil {
        slog.Warn("correlation recent query failed", "error", err)
        writeError(w, http.StatusBadRequest, err.Error())
        return
    }
    writeJSON(w, http.StatusOK, map[string]any{
        "window_hours": int(window / time.Hour),
        "count":        len(rows),
        "rows":         rows,
    })
}
