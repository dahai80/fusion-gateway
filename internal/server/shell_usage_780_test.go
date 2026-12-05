package server

import (
    "context"
    "encoding/json"
    "net/http"
    "net/http/httptest"
    "testing"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/shell"
)

// Issue #780: GET /api/v1/shell/usage returns the calling shell user's own
// daily token line from the #779 ledger — own data only, no cross-user read.
func TestShellUsage_OwnDailyLedger(t *testing.T) {
    s := newTestServer()
    s.dailyTokens().record("user-1@local", 123)

    ctx := config.WithSnapshot(context.Background(), s.cfg)
    ctx = withShellClaims(ctx, shell.SessionClaims{Sub: "user-1", TenantID: "local"})
    req := httptest.NewRequest(http.MethodGet, "/api/v1/shell/usage", nil)
    req = req.WithContext(ctx)
    rec := httptest.NewRecorder()
    s.handleShellUsage(rec, req)
    if rec.Code != http.StatusOK {
        t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
    }
    var resp map[string]any
    if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
        t.Fatalf("decode: %v", err)
    }
    if resp["user_id"] != "user-1" {
        t.Fatalf("user_id = %v, want user-1", resp["user_id"])
    }
    if resp["tokens_used"].(float64) != 123 {
        t.Fatalf("tokens_used = %v, want 123", resp["tokens_used"])
    }
    if resp["day"] == "" {
        t.Fatalf("day must be populated")
    }
    if _, ok := resp["daily_cap"]; !ok {
        t.Fatalf("daily_cap must be present")
    }
}

// An empty tenant claim keys the ledger under the implicit "local" tenant,
// matching where recordAndCharge writes the shell-plane daily line.
func TestShellUsage_EmptyTenantDefaultsLocal(t *testing.T) {
    s := newTestServer()
    s.dailyTokens().record("user-2@local", 7)

    ctx := config.WithSnapshot(context.Background(), s.cfg)
    ctx = withShellClaims(ctx, shell.SessionClaims{Sub: "user-2"})
    req := httptest.NewRequest(http.MethodGet, "/api/v1/shell/usage", nil)
    req = req.WithContext(ctx)
    rec := httptest.NewRecorder()
    s.handleShellUsage(rec, req)
    var resp map[string]any
    _ = json.Unmarshal(rec.Body.Bytes(), &resp)
    if resp["tokens_used"].(float64) != 7 {
        t.Fatalf("tokens_used = %v, want 7", resp["tokens_used"])
    }
    if resp["tenant_id"] != "local" {
        t.Fatalf("tenant_id = %v, want local", resp["tenant_id"])
    }
}

// A user with no traffic today reads 0, never another user's spend.
func TestShellUsage_NoTrafficReadsZero(t *testing.T) {
    s := newTestServer()
    s.dailyTokens().record("someone-else@local", 999)

    ctx := config.WithSnapshot(context.Background(), s.cfg)
    ctx = withShellClaims(ctx, shell.SessionClaims{Sub: "fresh-user", TenantID: "local"})
    req := httptest.NewRequest(http.MethodGet, "/api/v1/shell/usage", nil)
    req = req.WithContext(ctx)
    rec := httptest.NewRecorder()
    s.handleShellUsage(rec, req)
    var resp map[string]any
    _ = json.Unmarshal(rec.Body.Bytes(), &resp)
    if resp["tokens_used"].(float64) != 0 {
        t.Fatalf("tokens_used = %v, want 0 (own data only)", resp["tokens_used"])
    }
}
