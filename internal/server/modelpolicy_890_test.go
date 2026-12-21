package server

// #890: the model-policy GET surfaces must apply the same tenant→global
// fallback that enforcement applies. A shell session for a tenant with no
// explicit policy (e.g. "default"/"local") used to see an empty policy on
// GET while enforcement quietly used the global "" namespace policy — the
// Composer then sent an empty model and chat was denied 403.

import (
    "encoding/json"
    "net/http"
    "net/http/httptest"
    "testing"

    "github.com/fusion-gateway/fusion-gateway/internal/adapter"
    "github.com/fusion-gateway/fusion-gateway/internal/middleware"
    "github.com/fusion-gateway/fusion-gateway/internal/modelpolicy"
)

func Test890_ModelPolicyGETFallsBackToGlobal(t *testing.T) {
    s := newTestServer()
    s.initModelPolicyStore()
    if err := s.modelPolicies.SetPolicy("", modelpolicy.Policy{
        DefaultModel:  "glm-5.3-flash",
        UserAllowlist: []string{"glm*"},
    }); err != nil {
        t.Fatalf("seed global policy: %v", err)
    }
    // Tenant "default" has no explicit policy.
    req := httptest.NewRequest(http.MethodGet, "/v1/model-policy", nil)
    ctx, p := middleware.EnsurePrincipal(req.Context())
    p.AuthMethod = "admin-jwt"
    p.Role = middleware.RoleAdmin
    ctx = adapter.WithTenant(ctx, "default")
    req = req.WithContext(ctx)
    w := httptest.NewRecorder()
    s.handleModelPolicy(w, req)
    if w.Code != http.StatusOK {
        t.Fatalf("code = %d body=%s", w.Code, w.Body.String())
    }
    var out map[string]any
    if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
        t.Fatalf("decode: %v", err)
    }
    pol, _ := out["policy"].(map[string]any)
    if pol == nil {
        t.Fatalf("policy missing: %v", out)
    }
    if pol["default_model"] != "glm-5.3-flash" {
        t.Fatalf("GET must fall back to the global default_model, got %v", pol["default_model"])
    }
    al, _ := pol["user_allowlist"].([]any)
    if len(al) != 1 || al[0] != "glm*" {
        t.Fatalf("GET must fall back to the global user_allowlist, got %v", pol["user_allowlist"])
    }
    if out["policy_source"] != "global" {
        t.Fatalf("policy_source must say global, got %v", out["policy_source"])
    }
}

func Test890_ModelPolicyGETTenantPolicyWins(t *testing.T) {
    s := newTestServer()
    s.initModelPolicyStore()
    if err := s.modelPolicies.SetPolicy("", modelpolicy.Policy{
        DefaultModel: "glm-5.3-flash",
    }); err != nil {
        t.Fatalf("seed global policy: %v", err)
    }
    if err := s.modelPolicies.SetPolicy("default", modelpolicy.Policy{
        DefaultModel: "mlx/local-tenant",
    }); err != nil {
        t.Fatalf("seed tenant policy: %v", err)
    }
    req := httptest.NewRequest(http.MethodGet, "/v1/model-policy", nil)
    ctx, p := middleware.EnsurePrincipal(req.Context())
    p.AuthMethod = "admin-jwt"
    p.Role = middleware.RoleAdmin
    ctx = adapter.WithTenant(ctx, "default")
    req = req.WithContext(ctx)
    w := httptest.NewRecorder()
    s.handleModelPolicy(w, req)
    var out map[string]any
    _ = json.Unmarshal(w.Body.Bytes(), &out)
    pol, _ := out["policy"].(map[string]any)
    if pol["default_model"] != "mlx/local-tenant" {
        t.Fatalf("explicit tenant policy must win, got %v", pol["default_model"])
    }
    if out["policy_source"] != "tenant" {
        t.Fatalf("policy_source must say tenant, got %v", out["policy_source"])
    }
}

func Test890_ShellModelPolicyFallsBackToGlobal(t *testing.T) {
    s := newShellTestServer(t, false)
    s.modelPolicies = modelpolicy.NewStore()
    if err := s.modelPolicies.SetPolicy("", modelpolicy.Policy{
        DefaultModel:  "mlx/global-default",
        UserAllowlist: []string{"mlx/*"},
    }); err != nil {
        t.Fatalf("seed global policy: %v", err)
    }
    // Shell session tenant is "local"; no explicit policy stored for it.
    _, resp := loginShell(t, s, "alice", "alicepw")
    token, _ := resp["token"].(string)
    req := httptest.NewRequest(http.MethodGet, "/api/v1/shell/model-policy?module=fusion-doc", nil)
    req.Header.Set("Authorization", "Bearer "+token)
    w := httptest.NewRecorder()
    s.withShellSession(s.handleShellModelPolicy)(w, req)
    if w.Code != http.StatusOK {
        t.Fatalf("code = %d body=%s", w.Code, w.Body.String())
    }
    var out map[string]any
    _ = json.Unmarshal(w.Body.Bytes(), &out)
    if out["resolved_model"] != "mlx/global-default" {
        t.Fatalf("resolved_model must fall back to the global default_model, got %v", out)
    }
    if out["source"] != "tenant_default" {
        t.Fatalf("source = %v", out["source"])
    }
    al, _ := out["allowlist"].([]any)
    if len(al) != 1 || al[0] != "mlx/*" {
        t.Fatalf("allowlist must fall back to the global user_allowlist, got %v", out["allowlist"])
    }
}
