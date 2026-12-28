package server

// #2144 follow-up: #980 closed the non-stream A4 allowlist bypass; two late
// backend-pinning paths still switch a local-forced decision to cloud
// without re-checking the routing.cloud_models predicate:
//   - the A4 stream-establish fallback
//   - the #301 overflow-cooldown pre-divert
// This file pins the remaining two paths to the same fail-closed contract.

import (
    "fmt"
    "net/http"
    "net/http/httptest"
    "testing"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
)

func new2144PinServer(t *testing.T, chatStatus int) (*Server, *httptest.Server, *divertCountingCloud) {
    t.Helper()
    s, srv := newDivertMLXServer(t, []string{"qwen-local"}, chatStatus)
    s.cfg.Config.Routing.Fallback.CloudDefault = "glm-5"
    s.cfg.Config.Routing.Fallback.Overflow.Enabled = true
    s.cfg.Config.Routing.Fallback.Overflow.CostCeiling = 100
    cloud := newDivertCountingCloud("glm-5")
    s.pool.Register("glm-5", cloud, config.BackendConfig{Type: "openai-compatible", Enabled: true})
    // qwen-local is NOT allowlisted for cloud; glm-5 is.
    s.cfg.Config.Routing.CloudModels = []string{"glm-*"}
    return s, srv, cloud
}

// Stream establish overflow: a model that missed the cloud_models allowlist
// must NOT be dispatched to cloud when the local stream-establish fails;
// an explicit retryable rejection returns (same shape as the #906 privacy
// re-check and the #980 non-stream A4 guard).
func Test2144_AllowlistMissStreamOverflowBlocked(t *testing.T) {
    s, srv, cloud := new2144PinServer(t, http.StatusInternalServerError)
    defer srv.Close()

    req := mustChatReq(t, `{"model":"qwen-local","messages":[{"role":"user","content":"hi"}],"stream":true}`, s.cfg)
    rec := httptest.NewRecorder()
    s.handleChatCompletions(rec, req)

    if cloud.hits.Load() != 0 {
        t.Fatalf("allowlist-missed stream request must never reach the cloud provider, got %d calls", cloud.hits.Load())
    }
    if rec.Code != http.StatusTooManyRequests {
        t.Fatalf("expected explicit retryable 429 rejection, got %d: %s", rec.Code, rec.Body.String())
    }
    if rec.Header().Get("Retry-After") == "" {
        t.Fatalf("Retry-After header missing on allowlist-pin rejection")
    }
}

// #301 overflow-cooldown pre-divert: with a cooldown armed and local healthy,
// an allowlist-missed model must keep its local decision instead of being
// diverted straight to cloud.
func Test2144_CooldownDivertRespectsAllowlist(t *testing.T) {
    s, srv, cloud := new2144PinServer(t, http.StatusOK)
    defer srv.Close()
    s.cfg.Config.Routing.Fallback.Overflow.Cooldown = time.Minute
    s.overflow.armCooldown(time.Now(), s.cfg.Config.Routing.Fallback.Overflow.Cooldown)

    req := mustChatReq(t, fmt.Sprintf(`{"model":"qwen-local","messages":[{"role":"user","content":"hi"}],"stream":false}`), s.cfg)
    rec := httptest.NewRecorder()
    s.handleChatCompletions(rec, req)

    if cloud.hits.Load() != 0 {
        t.Fatalf("cooldown divert must not send an allowlist-missed model to cloud, got %d calls", cloud.hits.Load())
    }
    if rec.Code != http.StatusOK {
        t.Fatalf("request must be served by the healthy local backend, got %d: %s", rec.Code, rec.Body.String())
    }
}

// Escape hatch: a model ON the allowlist still overflows normally (regression
// guard against over-blocking).
func Test2144_AllowlistedModelStillOverflows(t *testing.T) {
    s, srv, cloud := new2144PinServer(t, http.StatusInternalServerError)
    defer srv.Close()

    req := mustChatReq(t, `{"model":"glm-5","messages":[{"role":"user","content":"hi"}],"stream":false}`, s.cfg)
    rec := httptest.NewRecorder()
    s.handleChatCompletions(rec, req)

    if cloud.hits.Load() == 0 {
        t.Fatalf("allowlisted model should still overflow to cloud on local failure, got 0 calls (code %d: %s)", rec.Code, rec.Body.String())
    }
}
