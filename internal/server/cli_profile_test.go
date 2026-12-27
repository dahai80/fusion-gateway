package server

import (
    "encoding/json"
    "net/http"
    "net/http/httptest"
    "testing"

    "github.com/fusion-gateway/fusion-gateway/internal/store"
)

func profileTestMux(s *Server) *http.ServeMux {
    mux := http.NewServeMux()
    s.registerProfileRoutes(mux)
    return mux
}

// #973: OAuth profile endpoint for fusion-code. fusion-code PR #586 renamed
// the client path from /api/claude_cli_profile to /api/fusion_cli_profile;
// the gateway serves both paths from one handler, with the profile derived
// from the team bound to the presenting key.

func Test973_ProfileReturnsTeamBoundProfile(t *testing.T) {
    s := newTestServer()
    mx := profileTestMux(s)
    if err := s.store.CreateTeam(&store.Team{ID: "team-a", Name: "Team A", Tier: "heavy"}); err != nil {
        t.Fatalf("create team: %v", err)
    }
    if err := s.store.BindKeyToTeam("k-profile", "team-a"); err != nil {
        t.Fatalf("bind key: %v", err)
    }

    req := httptest.NewRequest(http.MethodGet, "/api/fusion_cli_profile?account_uuid=acc-123", nil)
    req.Header.Set("x-api-key", "k-profile")
    rec := httptest.NewRecorder()
    mx.ServeHTTP(rec, req)

    if rec.Code != http.StatusOK {
        t.Fatalf("status: %d body=%s", rec.Code, rec.Body.String())
    }
    var out struct {
        Account struct {
            UUID        string `json:"uuid"`
            Email       string `json:"email"`
            DisplayName string `json:"display_name"`
        } `json:"account"`
        Organization struct {
            UUID             string `json:"uuid"`
            OrganizationType string `json:"organization_type"`
            RateLimitTier    string `json:"rate_limit_tier"`
        } `json:"organization"`
    }
    if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
        t.Fatalf("decode: %v body=%s", err, rec.Body.String())
    }
    if out.Account.UUID != "acc-123" {
        t.Fatalf("account uuid: %q, want acc-123", out.Account.UUID)
    }
    if out.Organization.UUID != "team-a" {
        t.Fatalf("org uuid: %q, want team-a", out.Organization.UUID)
    }
    if out.Organization.RateLimitTier != "heavy" {
        t.Fatalf("rate limit tier: %q, want heavy", out.Organization.RateLimitTier)
    }
}

func Test973_ProfileLegacyAliasPath(t *testing.T) {
    s := newTestServer()
    mx := profileTestMux(s)
    req := httptest.NewRequest(http.MethodGet, "/api/claude_cli_profile", nil)
    req.Header.Set("x-api-key", "some-key")
    rec := httptest.NewRecorder()
    mx.ServeHTTP(rec, req)

    if rec.Code != http.StatusOK {
        t.Fatalf("status: %d body=%s", rec.Code, rec.Body.String())
    }
    var out map[string]any
    if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
        t.Fatalf("decode: %v", err)
    }
    if _, ok := out["account"]; !ok {
        t.Fatalf("missing account in response: %s", rec.Body.String())
    }
    if _, ok := out["organization"]; !ok {
        t.Fatalf("missing organization in response: %s", rec.Body.String())
    }
}

func Test973_ProfileDerivedAccountUUIDIsStable(t *testing.T) {
    s := newTestServer()
    mx := profileTestMux(s)
    mk := func() string {
        req := httptest.NewRequest(http.MethodGet, "/api/fusion_cli_profile", nil)
        req.Header.Set("x-api-key", "same-key")
        rec := httptest.NewRecorder()
        mx.ServeHTTP(rec, req)
        if rec.Code != http.StatusOK {
            t.Fatalf("status: %d", rec.Code)
        }
        var out struct {
            Account struct {
                UUID string `json:"uuid"`
            } `json:"account"`
        }
        if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
            t.Fatalf("decode: %v", err)
        }
        return out.Account.UUID
    }
    first, second := mk(), mk()
    if first == "" || first != second {
        t.Fatalf("derived uuid unstable or empty: %q vs %q", first, second)
    }
}
