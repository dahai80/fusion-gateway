package server

// #2144 regression: the cloud_models allowlist pin (P0.15, #265) must hold on
// every late backend-pinning path. The A4 overflow (non-stream + stream
// establish) and the #301 overflow-cooldown pre-divert all switched a
// local-forced decision to cloud without re-checking the allowlist — a local
// failure leaked allowlist-missed models to public cloud (observed live
// 2026-12-27: cloud_models_allowlist_miss forced local, then A4 fallback sent
// the same request to glm-5).

import (
    "fmt"
    "net/http"
    "net/http/httptest"
    "testing"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/router"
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

// Non-stream A4: local fails, model missed the cloud_models allowlist — the
// fallback must NOT dispatch to cloud; an explicit retryable rejection
// returns, same fail-closed shape as the #906 privacy re-check.
func Test2144_AllowlistMissNonStreamOverflowBlocked(t *testing.T) {
    s, srv, cloud := new2144PinServer(t, http.StatusInternalServerError)
    defer srv.Close()

    req := mustChatReq(t, `{"model":"qwen-local","messages":[{"role":"user","content":"hi"}],"stream":false}`, s.cfg)
    rec := httptest.NewRecorder()
    s.handleChatCompletions(rec, req)

    if cloud.hits.Load() != 0 {
        t.Fatalf("allowlist-missed model must never reach the cloud provider, got %d calls", cloud.hits.Load())
    }
    if rec.Code != http.StatusTooManyRequests {
        t.Fatalf("expected explicit retryable 429 rejection, got %d: %s", rec.Code, rec.Body.String())
    }
    if rec.Header().Get("Retry-After") == "" {
        t.Fatalf("Retry-After header missing on allowlist-pin rejection")
    }
}

// Stream establish overflow: same contract on the streaming path.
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
    req = req.WithContext(router.WithPrivacyPin(req.Context(), true, true))
    rec := httptest.NewRecorder()
    s.handleChatCompletions(rec, req)

    if cloud.hits.Load() == 0 {
        t.Fatalf("allowlisted model should still overflow to cloud on local failure, got 0 calls (code %d: %s)", rec.Code, rec.Body.String())
    }
}
