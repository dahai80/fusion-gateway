package server

import (
    "net/http"
    "net/http/httptest"
    "strings"
    "testing"

    "github.com/fusion-gateway/fusion-gateway/internal/adapter"
    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/router"
)

func Test854_MissingCloudDefaultDoesNotRebalance(t *testing.T) {
    s := newTestServer()
    t.Cleanup(s.shutdownCancel)
    s.cfg.Config.Routing.Fallback.CloudDefault = "removed"
    s.cfg.Config.Backends = map[string]config.BackendConfig{}
    s.cfg.Config.Models.Aliases = map[string]string{"flash": "cloud-a/glm-5.3-flash"}
    s.cfg.Config.Routing.CloudModels = []string{"glm-5.3-flash"}
    s.router.SetLocalReady(false)
    s.cloudStrategy = router.NewCloudStrategy(config.CloudRoutingConfig{Strategy: "round-robin"}, nil)
    for _, name := range []string{"cloud-a", "cloud-b"} {
        be := config.BackendConfig{Type: "openai-compatible", Enabled: true}
        s.cfg.Config.Backends[name] = be
        s.pool.Register(name, &mockProvider{name: name, healthy: true, chatResp: &adapter.ChatResponse{ID: name}}, be)
    }

    for _, tc := range []struct {
        model  string
        status int
        body   string
    }{
        {"glm-5.3-flash", http.StatusServiceUnavailable, "Cloud backend not available"},
        {"flash", http.StatusOK, `"id":"cloud-a"`},
    } {
        t.Run(tc.model, func(t *testing.T) {
            req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"`+tc.model+`","messages":[{"role":"user","content":"hello"}]}`))
            req = req.WithContext(config.WithSnapshot(req.Context(), s.cfg))
            rec := httptest.NewRecorder()
            s.handleChatCompletions(rec, req)
            if rec.Code != tc.status || !strings.Contains(rec.Body.String(), tc.body) {
                t.Fatalf("expected status %d and %q, got %d: %s", tc.status, tc.body, rec.Code, rec.Body.String())
            }
        })
    }
}
