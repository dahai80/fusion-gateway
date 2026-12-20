package server

// #906 regression: a local_only privacy pin must hold on every late
// backend-pinning path. The A4 overflow (non-stream + stream establish) and
// the #301 overflow-cooldown pre-divert all switch a local decision to cloud
// without re-checking the privacy allowed set — a local failure then leaked
// the request to public cloud in violation of #800.

import (
    "fmt"
    "net/http"
    "net/http/httptest"
    "testing"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/router"
)

func new906PrivacyServer(t *testing.T, chatStatus int) (*Server, *httptest.Server, *divertCountingCloud) {
    t.Helper()
    s, srv := newDivertMLXServer(t, []string{"qwen-local"}, chatStatus)
    s.cfg.Config.Routing.Fallback.CloudDefault = "glm-5"
    s.cfg.Config.Routing.Fallback.Overflow.Enabled = true
    s.cfg.Config.Routing.Fallback.Overflow.CostCeiling = 100
    cloud := newDivertCountingCloud("glm-5")
    s.pool.Register("glm-5", cloud, config.BackendConfig{Type: "openai-compatible", Enabled: true})
    s.cfg.Config.Routing.PrivacyConstraints.Enabled = true
    return s, srv, cloud
}

// Non-stream A4: local fails, request pinned local_only — the fallback must
// NOT dispatch to the public cloud; an explicit retryable rejection returns.
func Test906_LocalOnlyNonStreamOverflowBlocked(t *testing.T) {
    s, srv, cloud := new906PrivacyServer(t, http.StatusInternalServerError)
    defer srv.Close()

    req := mustChatReq(t, `{"model":"qwen-local","messages":[{"role":"user","content":"hi"}],"stream":false}`, s.cfg)
    req = req.WithContext(router.WithPrivacyPin(req.Context(), true, false))
    rec := httptest.NewRecorder()
    s.handleChatCompletions(rec, req)

    if cloud.hits.Load() != 0 {
        t.Fatalf("local_only request must never reach the cloud provider, got %d calls", cloud.hits.Load())
    }
    if rec.Code != http.StatusTooManyRequests {
        t.Fatalf("expected explicit retryable 429 rejection, got %d: %s", rec.Code, rec.Body.String())
    }
    if rec.Header().Get("Retry-After") == "" {
        t.Fatalf("Retry-After header missing on privacy rejection")
    }
}

// Stream establish overflow: same contract on the streaming path.
func Test906_LocalOnlyStreamOverflowBlocked(t *testing.T) {
    s, srv, cloud := new906PrivacyServer(t, http.StatusInternalServerError)
    defer srv.Close()

    req := mustChatReq(t, `{"model":"qwen-local","messages":[{"role":"user","content":"hi"}],"stream":true}`, s.cfg)
    req = req.WithContext(router.WithPrivacyPin(req.Context(), true, false))
    rec := httptest.NewRecorder()
    s.handleChatCompletions(rec, req)

    if cloud.hits.Load() != 0 {
        t.Fatalf("local_only stream request must never reach the cloud provider, got %d calls", cloud.hits.Load())
    }
    if rec.Code != http.StatusTooManyRequests {
        t.Fatalf("expected explicit retryable 429 rejection, got %d: %s", rec.Code, rec.Body.String())
    }
    if rec.Header().Get("Retry-After") == "" {
        t.Fatalf("Retry-After header missing on privacy rejection")
    }
}

// #301 overflow-cooldown pre-divert: with a cooldown armed, a local_only
// request must keep its local decision (served by the healthy local backend)
// instead of being diverted straight to cloud.
func Test906_CooldownDivertRespectsPrivacy(t *testing.T) {
    s, srv, cloud := new906PrivacyServer(t, http.StatusOK)
    defer srv.Close()
    s.cfg.Config.Routing.Fallback.Overflow.Cooldown = time.Minute
    s.overflow.armCooldown(time.Now(), s.cfg.Config.Routing.Fallback.Overflow.Cooldown)

    req := mustChatReq(t, fmt.Sprintf(`{"model":"qwen-local","messages":[{"role":"user","content":"hi"}],"stream":false}`), s.cfg)
    req = req.WithContext(router.WithPrivacyPin(req.Context(), true, false))
    rec := httptest.NewRecorder()
    s.handleChatCompletions(rec, req)

    if cloud.hits.Load() != 0 {
        t.Fatalf("cooldown divert must not send a local_only request to cloud, got %d calls", cloud.hits.Load())
    }
    if rec.Code != http.StatusOK {
        t.Fatalf("request must be served by the healthy local backend, got %d: %s", rec.Code, rec.Body.String())
    }
}
