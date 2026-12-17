package server

import (
    "bytes"
    "encoding/json"
    "net/http"
    "net/http/httptest"
    "testing"

    "github.com/fusion-gateway/fusion-gateway/internal/admin"
    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/middleware"
    "github.com/fusion-gateway/fusion-gateway/internal/router"
)

func Test843_AdminStateHistoryOverrideAndAuthorization(t *testing.T) {
    s, _ := canary843Server(t, &mockProvider{name: "fusion-mlx", healthy: true})
    if err := s.router.Canary().Register("qwen", "lora-nightly", 0.2, true); err != nil {
        t.Fatal(err)
    }
    body := bytes.NewBufferString(`{"model":"qwen","role":"coder","reason":"fault injection confirmed"}`)
    req := httptest.NewRequest(http.MethodPost, "/admin/api/canary/rollback/override", body)
    req = req.WithContext(middleware.ContextWithPrincipal(req.Context(), &middleware.Principal{
        Role: middleware.RoleAdmin,
        KeyConfig: &config.AuthKeyConfig{Name: "ops-admin"},
    }))
    rec := httptest.NewRecorder()
    s.withAdminOnly(s.handleCanaryRollbackOverride)(rec, req)
    if rec.Code != http.StatusOK {
        t.Fatalf("override status %d: %s", rec.Code, rec.Body.String())
    }
    history := s.router.CanaryRollback().History()
    if len(history) != 1 || history[0].Actor != "ops-admin" || history[0].Action != "manual_stable" {
        t.Fatalf("override audit missing verified actor: %+v", history)
    }

    req = httptest.NewRequest(http.MethodGet, "/admin/api/canary/rollback/state", nil)
    req = req.WithContext(middleware.ContextWithPrincipal(req.Context(), &middleware.Principal{Role: middleware.RoleViewer}))
    rec = httptest.NewRecorder()
    s.withAdminOnly(s.handleCanaryRollbackState)(rec, req)
    if rec.Code != http.StatusForbidden {
        t.Fatalf("viewer reached admin state: %d", rec.Code)
    }

    req = httptest.NewRequest(http.MethodGet, "/admin/api/canary/rollback/state", nil)
    req = req.WithContext(middleware.ContextWithPrincipal(req.Context(), &middleware.Principal{Role: middleware.RoleAdmin}))
    rec = httptest.NewRecorder()
    s.withAdminOnly(s.handleCanaryRollbackState)(rec, req)
    if rec.Code != http.StatusOK {
        t.Fatalf("state status %d: %s", rec.Code, rec.Body.String())
    }
    var state struct {
        Roles []router.CanaryRoleStatus `json:"roles"`
    }
    if err := json.Unmarshal(rec.Body.Bytes(), &state); err != nil || len(state.Roles) != 1 || !state.Roles[0].ManualStable {
        t.Fatalf("state readback mismatch: %s (%v)", rec.Body.String(), err)
    }

    req = httptest.NewRequest(http.MethodGet, "/admin/api/canary/rollback/history", nil)
    req = req.WithContext(middleware.ContextWithPrincipal(req.Context(), &middleware.Principal{Role: middleware.RoleAdmin}))
    rec = httptest.NewRecorder()
    s.withAdminOnly(s.handleCanaryRollbackHistory)(rec, req)
    if rec.Code != http.StatusOK {
        t.Fatalf("history status %d: %s", rec.Code, rec.Body.String())
    }
}

func Test843_AdminOverrideRejectsAnonymousActor(t *testing.T) {
    s, _ := canary843Server(t, &mockProvider{name: "fusion-mlx", healthy: true})
    if err := s.router.Canary().Register("qwen", "lora-nightly", 0.2, true); err != nil {
        t.Fatal(err)
    }
    req := httptest.NewRequest(http.MethodPost, "/admin/api/canary/rollback/override", bytes.NewBufferString(`{"model":"qwen","role":"coder","reason":"manual"}`))
    req = req.WithContext(middleware.ContextWithPrincipal(req.Context(), &middleware.Principal{Role: middleware.RoleAdmin}))
    rec := httptest.NewRecorder()
    s.withAdminOnly(s.handleCanaryRollbackOverride)(rec, req)
    if rec.Code != http.StatusForbidden {
        t.Fatalf("anonymous admin actor was audited: %d %s", rec.Code, rec.Body.String())
    }
}

func Test843_AdminJWTOverrideAuditsVerifiedUsername(t *testing.T) {
    s, _ := canary843Server(t, &mockProvider{name: "fusion-mlx", healthy: true})
    auth, err := admin.NewAdminAuth("canary-843-admin-jwt-secret-at-least-32-characters", map[string]string{"ops-user": "test-password"})
    if err != nil {
        t.Fatal(err)
    }
    s.adminAuth = auth
    token, err := auth.GenerateToken("ops-user", "admin")
    if err != nil {
        t.Fatal(err)
    }
    if err := s.router.Canary().Register("qwen", "lora-nightly", 0.2, true); err != nil {
        t.Fatal(err)
    }
    req := httptest.NewRequest(http.MethodPost, "/admin/api/canary/rollback/override", bytes.NewBufferString(`{"model":"qwen","role":"coder","reason":"signed admin action"}`))
    req.Header.Set("Authorization", "Bearer "+token)
    rec := httptest.NewRecorder()
    s.withAdminOnly(s.handleCanaryRollbackOverride)(rec, req)
    if rec.Code != http.StatusOK {
        t.Fatalf("signed admin override rejected: %d %s", rec.Code, rec.Body.String())
    }
    history := s.router.CanaryRollback().History()
    if len(history) != 1 || history[0].Actor != "ops-user" {
        t.Fatalf("signed admin username not preserved in audit: %+v", history)
    }
}
