package server

// RFC-012 stage 2b (gateway#800): per-request privacy pin. Two headers:
//
//   - X-Fusion-Privacy: local_only — honored from ANY authenticated caller:
//     a self-restriction ("my data must not leave my boundary"). The caller
//     can only narrow its own routing, so no trust gate is needed.
//   - X-Fusion-Data-Taint: tainted — honored ONLY from trusted callers
//     (master key or correlation.trusted_task_keys, same trust plane as the
//     #790 task context): a tainted flag changes where data may go, so an
//     untrusted caller's flag is ignored and the request stays in the
//     default allowed set.

import (
    "context"
    "encoding/json"
    "log/slog"
    "net/http"
    "strings"

    "github.com/fusion-gateway/fusion-gateway/internal/middleware"
    "github.com/fusion-gateway/fusion-gateway/internal/router"
)

const (
    privacyHeader      = "X-Fusion-Privacy"
    dataTaintHeader    = "X-Fusion-Data-Taint"
    privacyValLocalOnly = "local_only"
    taintValTainted     = "tainted"
)

// parsePrivacyPin reads the raw privacy headers off the request.
func parsePrivacyPin(r *http.Request) (localOnly, tainted bool) {
    if strings.EqualFold(strings.TrimSpace(r.Header.Get(privacyHeader)), privacyValLocalOnly) {
        localOnly = true
    }
    if strings.EqualFold(strings.TrimSpace(r.Header.Get(dataTaintHeader)), taintValTainted) {
        tainted = true
    }
    return localOnly, tainted
}

// privacyPinForSink applies the trust gate: taint from an untrusted caller
// is dropped so the flag cannot be spoofed into rerouting other tenants'
// traffic. (Engine-side gate lives in router.resolveAllowedSet; this helper
// exists for server-layer sinks that need the same verdict.)
func privacyPinForSink(r *http.Request, keyName string, isMaster bool, trustedKeys []string) (localOnly, tainted bool) {
    localOnly, taintedRaw := parsePrivacyPin(r)
    tainted = taintedRaw
    if tainted && !taskTrusted(keyName, isMaster, trustedKeys) {
        tainted = false
    }
    return localOnly, tainted
}

// routeReceiptPayload is the metadata-only receipt envelope stamped on the
// request log / correlation row and echoed as a response header. The
// ReceiptEntry shape has no content-bearing field (engine-side guarantee),
// so this can never carry prompt or completion text.
type routeReceiptPayload struct {
    Decision       string                `json:"decision"`
    Reason         string                `json:"reason"`
    DecideMS       float64               `json:"decide_ms"`
    PriceVersion   string                `json:"price_version,omitempty"`
    EstCostUSD     float64               `json:"estimated_cost_usd,omitempty"`
    Tier           string                `json:"tier,omitempty"`
    Receipt        []router.ReceiptEntry `json:"receipt,omitempty"`
}

// stampRouteReceipt (RFC-012 2b, gateway#800): record the routing receipt on
// the request-log entry and echo it as X-Fusion-Route-Receipt. Call right
// after the routing decision is final (post qualified-lock) so every
// early-exit path still carries the receipt. No-op when the receipt is
// empty and the decision carried no timing (feature untouched).
func stampRouteReceipt(ctx context.Context, w http.ResponseWriter, decision *router.RouteDecision) {
    if decision == nil || (len(decision.Receipt) == 0 && decision.DecideMS == 0 && decision.PriceVersion == "") {
        return
    }
    payload, err := json.Marshal(routeReceiptPayload{
        Decision:     string(decision.Backend),
        Reason:       decision.Reason,
        DecideMS:     decision.DecideMS,
        PriceVersion: decision.PriceVersion,
        EstCostUSD:   decision.EstCostUSD,
        Tier:         decision.Tier,
        Receipt:      decision.Receipt,
    })
    if err != nil {
        slog.Warn("route receipt marshal failed", "error", err)
        return
    }
    if entry := middleware.GetRequestLog(ctx); entry != nil {
        entry.RouteReceipt = string(payload)
    }
    if w != nil {
        w.Header().Set("X-Fusion-Route-Receipt", string(payload))
    }
}
