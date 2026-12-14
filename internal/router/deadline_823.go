package router

// Deadline-aware divert (gateway#823): interactive callers pass
// X-Fusion-Deadline (relative remaining budget in ms, parsed server-side).
// The router forecasts the local TTFT as current queue depth x recent TTFT
// p95 (existing fusion-mlx /metrics hardware scrape — no new exporter) and
// diverts to cloud when the forecast alone exceeds the deadline and the
// cloud is in the #800 allowed set. When neither path can make the
// deadline, OnMiss governs: serve_local (default) or reject_504. Deadline
// requests skip the warm-prefix stay-local pin (latency outranks cache
// warmth); the privacy allowed set still wins unconditionally.

import (
    "log/slog"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
)

// deadlineActive reports whether this request carries an active deadline
// contract under the current config (shared with the warm-prefix skip).
func deadlineActive(cfg *config.ConfigSnapshot, req *RouteRequest) bool {
    return cfg.Config.Routing.Deadline.Enabled && req.DeadlineMS > 0
}

// forecastLocalTTFTMS returns the queue-depth TTFT forecast in ms, or 0
// when no forecast basis exists (no scrape yet, empty queue, or unknown
// service time — a 0 return is "no opinion", never "instant").
func (e *Engine) forecastLocalTTFTMS() float64 {
    e.hardwareMu.RLock()
    hw := e.hwCollector
    e.hardwareMu.RUnlock()
    if hw == nil {
        return 0
    }
    m := hw.Latest()
    if m.MLXRequestsWaiting <= 0 || m.MLXTTFTP95Seconds <= 0 {
        return 0
    }
    return float64(m.MLXRequestsWaiting) * m.MLXTTFTP95Seconds * 1000
}

// deadlineDecision maps the request deadline onto a divert/reject decision.
// Nil = no deadline contract active or the local path can still make it.
func (e *Engine) deadlineDecision(cfg *config.ConfigSnapshot, req *RouteRequest, set allowedSet, receipt *[]ReceiptEntry) *RouteDecision {
    if !deadlineActive(cfg, req) {
        return nil
    }
    forecastMS := e.forecastLocalTTFTMS()
    if forecastMS <= 0 || forecastMS <= float64(req.DeadlineMS) {
        return nil
    }
    if set.Cloud && cloudUsable(cfg, req) {
        *receipt = append(*receipt, ReceiptEntry{
            Candidate: "local",
            Verdict:   "rejected",
            Reason:    "deadline_budget_exceeded",
        })
        slog.Info("deadline divert: local TTFT forecast exceeds budget",
            "model", req.Model, "forecast_ms", forecastMS, "deadline_ms", req.DeadlineMS)
        return &RouteDecision{Backend: CloudBackend, Reason: "deadline_budget_exceeded"}
    }
    if cfg.Config.Routing.Deadline.OnMiss == "reject_504" {
        slog.Info("deadline miss with no usable cloud: rejecting 504",
            "model", req.Model, "forecast_ms", forecastMS, "deadline_ms", req.DeadlineMS)
        return &RouteDecision{
            Rejected:     true,
            Reason:       "deadline_unreachable",
            RejectStatus: 504,
            RejectDetail: "deadline cannot be met locally and cloud is not in the allowed set",
        }
    }
    // serve_local (default): fall through to the chain; the warm-prefix
    // stay-local pin is skipped for deadline requests (rfc_stages_805.go).
    slog.Debug("deadline miss on both paths, serving local best-effort",
        "model", req.Model, "forecast_ms", forecastMS, "deadline_ms", req.DeadlineMS)
    return nil
}
