package server

import (
    "crypto/sha256"
    "encoding/hex"
    "encoding/json"
    "log/slog"
    "net/http"
    "strings"

    "github.com/fusion-gateway/fusion-gateway/internal/middleware"
)

// #973: OAuth profile endpoint for fusion-code. fusion-code PR #586 renamed
// the client path from /api/claude_cli_profile to /api/fusion_cli_profile;
// the gateway serves both paths from one handler so cloud OAuth profile
// lookup keeps working against FUSION_PROFILE_API_URL pointing here.
//
// The profile is derived from the team bound to the presenting key
// (store.BindKeyToTeam / GetTeamByKey). Fields the gateway has no source of
// truth for (email, billing flags) are omitted rather than invented; the
// client treats them as optional.

type cliProfileAccount struct {
    UUID        string `json:"uuid"`
    Email       string `json:"email,omitempty"`
    DisplayName string `json:"display_name,omitempty"`
}

type cliProfileOrganization struct {
    UUID             string `json:"uuid"`
    OrganizationType string `json:"organization_type,omitempty"`
    RateLimitTier    string `json:"rate_limit_tier,omitempty"`
}

type cliProfileResponse struct {
    Account      cliProfileAccount      `json:"account"`
    Organization cliProfileOrganization `json:"organization"`
}

// deriveAccountUUID builds a stable, key-scoped pseudo-UUID (v4-shaped) for
// callers that pass no account_uuid: the same credential always gets the
// same identifier, different credentials never collide.
func deriveAccountUUID(key string) string {
    sum := sha256.Sum256([]byte("fusion-cli-profile:" + key))
    b := make([]byte, 16)
    copy(b, sum[:16])
    b[6] = (b[6] & 0x0f) | 0x40
    b[8] = (b[8] & 0x3f) | 0x80
    h := hex.EncodeToString(b)
    return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

func (s *Server) handleCLIProfile(w http.ResponseWriter, r *http.Request) {
    if r.Method != http.MethodGet {
        http.Error(w, `{"error":{"message":"method not allowed","type":"invalid_request_error"}}`, http.StatusMethodNotAllowed)
        return
    }
    key := middleware.ExtractAPIKey(r)
    if key == "" {
        http.Error(w, `{"error":{"message":"Invalid API key","type":"auth_error"}}`, http.StatusUnauthorized)
        return
    }

    resp := cliProfileResponse{}
    if s.store != nil {
        if team, err := s.store.GetTeamByKey(key); err == nil && team != nil {
            orgUUID := team.OrgID
            if orgUUID == "" {
                orgUUID = team.ID
            }
            resp = cliProfileResponse{
                Account: cliProfileAccount{
                    DisplayName: team.Name,
                },
                Organization: cliProfileOrganization{
                    UUID:             orgUUID,
                    OrganizationType: team.Tier,
                    RateLimitTier:    team.Tier,
                },
            }
        }
    }

    accountUUID := strings.TrimSpace(r.URL.Query().Get("account_uuid"))
    if accountUUID == "" {
        accountUUID = deriveAccountUUID(key)
    }
    resp.Account.UUID = accountUUID

    w.Header().Set("Content-Type", "application/json")
    w.WriteHeader(http.StatusOK)
    if err := json.NewEncoder(w).Encode(resp); err != nil {
        slog.Error("cli profile encode failed", "error", err)
    }
}

// registerProfileRoutes wires the #973 profile endpoints (new path + legacy
// alias) onto the mux, both behind the standard middleware chain so the
// presenting key is authenticated exactly like every other /api route.
func (s *Server) registerProfileRoutes(mux *http.ServeMux) {
    mux.HandleFunc("/api/fusion_cli_profile", s.withMiddleware(s.handleCLIProfile))
    mux.HandleFunc("/api/claude_cli_profile", s.withMiddleware(s.handleCLIProfile))
}
