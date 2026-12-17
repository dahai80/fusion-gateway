package server

import (
    "encoding/json"
    "fmt"
    "log/slog"
    "net/http"
    "strings"

    "github.com/fusion-gateway/fusion-gateway/internal/admin"
    "github.com/fusion-gateway/fusion-gateway/internal/adapter"
    "github.com/fusion-gateway/fusion-gateway/internal/middleware"
    "github.com/fusion-gateway/fusion-gateway/internal/shell"
    "github.com/fusion-gateway/fusion-gateway/internal/store"
)

// withPrincipalBridge (#499): runs the admin-JWT / shell-session bridges
// BEFORE the withMiddleware chain, so a Bearer admin-login JWT reaches
// APIKeyAuth as an already-set Principal{AuthMethod:"admin-jwt"} and hits
// the auth.go short-circuit instead of a 401. Unlike withAdminOnly it does
// NOT gate — the handler keeps its own role check, so plain API-key
// principals keep working and the master key still lands at the handler's
// RR3 reject. Registration shape: s.withPrincipalBridge(s.handler).
func (s *Server) withPrincipalBridge(handler http.HandlerFunc) http.HandlerFunc {
    return func(w http.ResponseWriter, r *http.Request) {
        r = s.bridgeShellSession(bridgeAdminJWT(r, s.adminAuth))
        s.withMiddleware(handler)(w, r)
    }
}

func (s *Server) withAdminOnly(handler http.HandlerFunc) http.HandlerFunc {
    return func(w http.ResponseWriter, r *http.Request) {
        // RR3 (audit P0): admin surface requires an admin role, NOT the
        // inference MasterKey. The inference and management planes must stay
        // separated — a leaked inference key must never reach config mutation,
        // GC, or team/org CRUD. IsAdmin delegates to EffectiveRole, which (post
        // RR3) maps master to RoleInference, so this rejects master. The extra
        // IsMasterKey guard is defense-in-depth: even if a future change re-maps
        // master toward admin, this explicit reject keeps the plane boundary.
        if middleware.IsMasterKey(r.Context()) {
            slog.Warn("admin endpoint rejected inference master key",
                "path", r.URL.Path, "method", r.Method,
                "note", "admin surface requires admin JWT, not inference master key")
            http.Error(w, `{"error":{"message":"Admin access required","type":"rbac_error","hint":"use an admin JWT from POST /admin/api/login (or a shell admin session); inference auth.api_keys and master_key are intentionally rejected on admin routes (RR3 plane separation)"}}`, http.StatusForbidden)
            return
        }
        // Bridge an admin-login JWT into middleware.Principal BEFORE the IsAdmin
        // check. The admin module issues its own JWT (AdminClaims{Role:"admin"})
        // via /admin/api/login; the admin module's own routes validate it through
        // requireAdminRole -> GetAdminClaims. But withAdminOnly checks
        // middleware.IsAdmin -> PrincipalFromContext, and the withMiddleware
        // chain (APIKeyAuth/OIDC/RBAC) never parses the admin JWT into Principal
        // — so a valid admin Bearer reached 403 on every withAdminOnly route
        // (/v1/browser/nodes, /admin/gc, /admin/teams, /admin/orgs, ...). This
        // bridge validates the Bearer as an admin JWT once and sets
        // Principal{Role:RoleAdmin, AuthMethod:"admin-jwt"}; the chain below
        // (withMiddleware -> APIKeyAuth/RBAC) honors the preset role instead of
        // overwriting it (see AuthMethod short-circuits in auth.go + rbac.go).
        // Fail-closed: an invalid/non-admin token leaves Principal untouched and
        // the IsAdmin check below denies. The master-key reject above still
        // fires first, so an inference key never reaches here as admin.
        r = bridgeAdminJWT(r, s.adminAuth)
        r = s.bridgeShellSession(r)
        if !middleware.IsAdmin(r.Context()) {
            slog.Warn("admin endpoint denied: not admin",
                "path", r.URL.Path, "method", r.Method)
            http.Error(w, `{"error":{"message":"Admin access required","type":"rbac_error","hint":"use an admin JWT from POST /admin/api/login (or a shell admin session); inference auth.api_keys are not admin credentials (RR3 plane separation)"}}`, http.StatusForbidden)
            return
        }
        s.withMiddleware(handler)(w, r)
    }
}

// bridgeAdminJWT validates an Authorization: Bearer admin-login JWT and, when
// valid, attaches a Principal{Role:RoleAdmin, AuthMethod:"admin-jwt"} to the
// request context so withAdminOnly's IsAdmin check passes. Returns the request
// unchanged (no Principal set) when there is no Bearer, the token is not an
// admin JWT, or admin auth is not configured — the caller then denies via
// IsAdmin. Non-fatal on adminAuth disabled (Enabled()==false) so a deployment
// without the admin module still fails closed at IsAdmin rather than panicking.
// bridgeShellSession validates an Authorization: Bearer shell-session token
// (#216, R-5 ③) and, when the token is valid AND the account still holds the
// admin role in the live UserStore (server-side role check — token claims
// alone are trusted for at most the TTL, the store is authoritative), attach
// Principal{Role:RoleAdmin, AuthMethod:"shell-session"}. Returns the request
// unchanged when there is no Bearer, web_shell is disabled, the token is not
// a shell session token, or the account is disabled/demoted — the IsAdmin
// check then denies. Runs after bridgeAdminJWT so a real admin JWT wins.
func (s *Server) bridgeShellSession(r *http.Request) *http.Request {
    if s.shellSessions == nil || s.shellUsers == nil {
        return r
    }
    // A principal already bridged (admin JWT) — shell fallback is skipped.
    if middleware.PrincipalFromContext(r.Context()) != nil {
        return r
    }
    token := bearerToken(r)
    if token == "" {
        return r
    }
    claims, err := s.shellSessions.Validate(token)
    if err != nil {
        return r
    }
    // #606: identity SSO sessions are governed by their signed claims, NOT
    // the local user store — an identity sub that collides with a local
    // username must never inherit the local account's elevation. Legacy
    // tokens issued before the origin field carry "" and are classified by
    // store lookup (a known sub = local path, an unknown sub falls through
    // to the identity rules below).
    if claims.Origin != shell.OriginIdentity {
        account, ok := s.shellUsers.Get(claims.Sub)
        if ok {
            if account.Disabled || !hasAnyRole(account.Roles, "admin") {
                slog.Warn("admin endpoint rejected shell session (account not admin)",
                    "path", r.URL.Path, "user", claims.Sub, "roles", account.Roles, "disabled", account.Disabled)
                return r
            }
            ctx := middleware.ContextWithPrincipal(r.Context(), &middleware.Principal{
                AuthMethod: "shell-session",
                Identity:   claims.Sub,
                Role:       middleware.RoleAdmin,
                IsMaster:   false,
            })
            // Tenant-scoped handlers (/v1/model-policy PUT) resolve the tenant from
            // the context, not the claims; without this the bridged admin wrote the
            // policy under tenant "" while the shell plane read tenant "local" and
            // never saw it.
            ctx = adapter.WithTenant(ctx, claims.TenantID)
            slog.Debug("shell session bridged to admin Principal", "path", r.URL.Path, "user", claims.Sub)
            return r.WithContext(ctx)
        }
    }
    // #606: identity-derived tenant admin (tenant_admin at SSO time, mapped
    // to the shell "admin" role by mapIdentityRoleToShell) bridges to
    // RoleTenantAdmin scoped to the session's own identity tenant. The
    // elevation happens HERE — before withMiddleware — so the preset
    // principal (AuthMethod "shell-session") short-circuits the API-key
    // middleware and the request reaches the handler instead of dying with
    // 401. Fail-closed rules (enforced again inside handleModelPolicy):
    //   - only admin-class session roles elevate;
    //   - the "" and "local" namespaces stay full-admin-only — a session
    //     pinned to tenant local (local password logins) never elevates;
    //   - the role authorizes only tenant-scoped surfaces; IsAdmin stays
    //     false so withAdminOnly routes keep rejecting it.
    if !hasAnyRole(claims.Roles, "admin") {
        slog.Debug("shell session bridge skipped: no admin-class role",
            "path", r.URL.Path, "user", claims.Sub, "roles", claims.Roles)
        return r
    }
    if claims.TenantID == "" || claims.TenantID == "local" {
        slog.Debug("shell session bridge skipped: tenant is not an identity tenant",
            "path", r.URL.Path, "user", claims.Sub, "tenant", claims.TenantID)
        return r
    }
    ctx := middleware.ContextWithPrincipal(r.Context(), &middleware.Principal{
        AuthMethod: "shell-session",
        Identity:   claims.Sub,
        Role:       middleware.RoleTenantAdmin,
        IsMaster:   false,
    })
    ctx = adapter.WithTenant(ctx, claims.TenantID)
    slog.Info("identity tenant-admin session bridged",
        "path", r.URL.Path, "user", claims.Sub, "tenant", claims.TenantID)
    return r.WithContext(ctx)
}

// handleAdminSSO: POST /admin/api/sso — one-click admin sign-in for the
// embedded console iframe (#471). The console SPA runs in a same-origin
// iframe inside the shell host, so the HttpOnly shell session cookie rides
// along; without a bridge the SPA demanded a SECOND login (shell session +
// admin password) before showing anything. This endpoint exchanges a valid
// shell session (Bearer or the shared-origin cookie) for the standard
// admin_token cookie — the exact contract /admin/api/login issues — so the
// SPA cannot tell the paths apart.
//
// Elevation rules (fail-closed, mirroring bridgeShellSession):
//   - the shell session must validate;
//   - the account must STILL hold the admin role in the live UserStore
//     (token claims are trusted for at most the TTL; the store is
//     authoritative) — disabled or demoted accounts are 403;
//   - a disabled/unconfigured admin module is 503 (the SPA falls back to
//     the classic login page);
//   - non-admin sessions are 403 and never receive a cookie.
func (s *Server) handleAdminSSO(w http.ResponseWriter, r *http.Request) {
    if r.Method != http.MethodPost {
        writeAdminSsoError(w, http.StatusMethodNotAllowed, "method not allowed")
        return
    }
    if s.adminAuth == nil || !s.adminAuth.Enabled() {
        slog.Warn("admin SSO refused: admin module not configured")
        writeAdminSsoError(w, http.StatusServiceUnavailable, "admin module not configured")
        return
    }
    if s.shellSessions == nil || s.shellUsers == nil {
        writeAdminSsoError(w, http.StatusUnauthorized, "shell session required")
        return
    }
    token := bearerToken(r)
    if token == "" {
        if c, err := r.Cookie(shellSessionCookieName); err == nil {
            token = c.Value
        }
    }
    if token == "" {
        writeAdminSsoError(w, http.StatusUnauthorized, "shell session required")
        return
    }
    claims, err := s.shellSessions.Validate(token)
    if err != nil {
        slog.Warn("admin SSO refused: invalid shell session")
        writeAdminSsoError(w, http.StatusUnauthorized, "invalid shell session")
        return
    }
    if !s.ssoAccountIsAdmin(claims.Sub) {
        slog.Warn("admin SSO refused: account not admin",
            "user", claims.Sub)
        writeAdminSsoError(w, http.StatusForbidden, "admin role required")
        return
    }
    adminToken, err := s.adminAuth.GenerateToken(claims.Sub, "admin")
    if err != nil {
        slog.Error("admin SSO token generation failed", "user", claims.Sub, "error", err)
        writeAdminSsoError(w, http.StatusInternalServerError, "token generation failed")
        return
    }
    s.adminAuth.SetSessionCookie(w, adminToken)
    slog.Info("admin SSO issued from shell session", "user", claims.Sub)
    w.Header().Set("Content-Type", "application/json")
    _ = json.NewEncoder(w).Encode(map[string]string{
        "username": claims.Sub,
        "role":     "admin",
        "sso":      "true",
    })
}

// ssoAccountIsAdmin applies the live-store role check: durable user store
// first (disabled accounts never elevate), then the in-memory bootstrap
// admin record (a deployment without configured users still has exactly one
// admin identity). Same shape as resolveShellUser + bridgeShellSession.
func (s *Server) ssoAccountIsAdmin(username string) bool {
    if a, ok := s.shellUsers.Get(username); ok {
        return !a.Disabled && hasAnyRole(a.Roles, "admin")
    }
    return s.shellBootstrap != nil && s.shellBootstrap.username == username
}

func writeAdminSsoError(w http.ResponseWriter, status int, msg string) {
    w.Header().Set("Content-Type", "application/json")
    w.WriteHeader(status)
    _ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func bridgeAdminJWT(r *http.Request, adminAuth *admin.AdminAuth) *http.Request {
    if adminAuth == nil || !adminAuth.Enabled() {
        return r
    }
    authz := r.Header.Get("Authorization")
    if !strings.HasPrefix(authz, "Bearer ") {
        return r
    }
    tokenStr := strings.TrimPrefix(authz, "Bearer ")
    claims, err := adminAuth.ValidateToken(tokenStr)
    if err != nil || claims == nil {
        return r
    }
    // Only the admin role (set by login.go GenerateToken(_, "admin")) grants the
    // admin plane. A token claiming a different role is not elevated.
    if claims.Role != "admin" {
        slog.Warn("admin endpoint rejected admin JWT with non-admin role",
            "path", r.URL.Path, "method", r.Method, "role", claims.Role)
        return r
    }
    ctx := middleware.ContextWithPrincipal(r.Context(), &middleware.Principal{
        AuthMethod: "admin-jwt",
        Identity:   claims.Username,
        Role:       middleware.RoleAdmin,
    })
    slog.Debug("admin JWT bridged to Principal", "path", r.URL.Path, "username", claims.Username)
    return r.WithContext(ctx)
}

func (s *Server) handleAdminTeams(w http.ResponseWriter, r *http.Request) {
    switch r.Method {
    case http.MethodGet:
        teams, err := s.store.ListTeams()
        if err != nil {
            http.Error(w, fmt.Sprintf(`{"error":{"message":"%s","type":"server_error"}}`, err.Error()), http.StatusInternalServerError)
            return
        }
        writeJSON(w, http.StatusOK, teams)
    case http.MethodPost:
        var team store.Team
        if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxAdminBodySize)).Decode(&team); err != nil {
            http.Error(w, `{"error":{"message":"Invalid request body","type":"invalid_request"}}`, http.StatusBadRequest)
            return
        }
        if team.ID == "" {
            http.Error(w, `{"error":{"message":"Team ID is required","type":"invalid_request"}}`, http.StatusBadRequest)
            return
        }
        if err := s.store.CreateTeam(&team); err != nil {
            http.Error(w, fmt.Sprintf(`{"error":{"message":"%s","type":"invalid_request"}}`, err.Error()), http.StatusConflict)
            return
        }
        writeJSON(w, http.StatusCreated, team)
    default:
        http.Error(w, `{"error":{"message":"Method not allowed","type":"invalid_request"}}`, http.StatusMethodNotAllowed)
    }
}

func (s *Server) handleAdminTeamsCRUD(w http.ResponseWriter, r *http.Request) {
    id := strings.TrimPrefix(r.URL.Path, "/admin/teams/")
    if id == "" {
        http.Error(w, `{"error":{"message":"Team ID required","type":"invalid_request"}}`, http.StatusBadRequest)
        return
    }
    switch r.Method {
    case http.MethodGet:
        team, err := s.store.GetTeam(id)
        if err != nil {
            http.Error(w, fmt.Sprintf(`{"error":{"message":"%s","type":"not_found"}}`, err.Error()), http.StatusNotFound)
            return
        }
        writeJSON(w, http.StatusOK, team)
    case http.MethodPut:
        var team store.Team
        if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxAdminBodySize)).Decode(&team); err != nil {
            http.Error(w, `{"error":{"message":"Invalid request body","type":"invalid_request"}}`, http.StatusBadRequest)
            return
        }
        team.ID = id
        if err := s.store.UpdateTeam(&team); err != nil {
            http.Error(w, fmt.Sprintf(`{"error":{"message":"%s","type":"not_found"}}`, err.Error()), http.StatusNotFound)
            return
        }
        writeJSON(w, http.StatusOK, team)
    case http.MethodDelete:
        if err := s.store.DeleteTeam(id); err != nil {
            http.Error(w, fmt.Sprintf(`{"error":{"message":"%s","type":"invalid_request"}}`, err.Error()), http.StatusBadRequest)
            return
        }
        w.WriteHeader(http.StatusNoContent)
    default:
        http.Error(w, `{"error":{"message":"Method not allowed","type":"invalid_request"}}`, http.StatusMethodNotAllowed)
    }
}

func (s *Server) handleAdminOrgs(w http.ResponseWriter, r *http.Request) {
    switch r.Method {
    case http.MethodGet:
        orgs, err := s.store.ListOrgs()
        if err != nil {
            http.Error(w, fmt.Sprintf(`{"error":{"message":"%s","type":"server_error"}}`, err.Error()), http.StatusInternalServerError)
            return
        }
        writeJSON(w, http.StatusOK, orgs)
    case http.MethodPost:
        var org store.Organization
        if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxAdminBodySize)).Decode(&org); err != nil {
            http.Error(w, `{"error":{"message":"Invalid request body","type":"invalid_request"}}`, http.StatusBadRequest)
            return
        }
        if org.ID == "" {
            http.Error(w, `{"error":{"message":"Organization ID is required","type":"invalid_request"}}`, http.StatusBadRequest)
            return
        }
        if err := s.store.CreateOrg(&org); err != nil {
            http.Error(w, fmt.Sprintf(`{"error":{"message":"%s","type":"invalid_request"}}`, err.Error()), http.StatusConflict)
            return
        }
        writeJSON(w, http.StatusCreated, org)
    default:
        http.Error(w, `{"error":{"message":"Method not allowed","type":"invalid_request"}}`, http.StatusMethodNotAllowed)
    }
}

func (s *Server) handleAdminOrgsCRUD(w http.ResponseWriter, r *http.Request) {
    id := strings.TrimPrefix(r.URL.Path, "/admin/orgs/")
    if id == "" {
        http.Error(w, `{"error":{"message":"Organization ID required","type":"invalid_request"}}`, http.StatusBadRequest)
        return
    }
    switch r.Method {
    case http.MethodGet:
        org, err := s.store.GetOrg(id)
        if err != nil {
            http.Error(w, fmt.Sprintf(`{"error":{"message":"%s","type":"not_found"}}`, err.Error()), http.StatusNotFound)
            return
        }
        writeJSON(w, http.StatusOK, org)
    case http.MethodDelete:
        if err := s.store.DeleteOrg(id); err != nil {
            http.Error(w, fmt.Sprintf(`{"error":{"message":"%s","type":"invalid_request"}}`, err.Error()), http.StatusBadRequest)
            return
        }
        w.WriteHeader(http.StatusNoContent)
    default:
        http.Error(w, `{"error":{"message":"Method not allowed","type":"invalid_request"}}`, http.StatusMethodNotAllowed)
    }
}

func writeJSON(w http.ResponseWriter, status int, v interface{}) {
    w.Header().Set("Content-Type", "application/json")
    w.WriteHeader(status)
    if err := json.NewEncoder(w).Encode(v); err != nil {
        slog.Error("failed to encode json response", "error", err)
    }
}

func (s *Server) handleBatches(w http.ResponseWriter, r *http.Request) {
    switch r.Method {
    case http.MethodPost:
        var req struct {
            Requests         []store.BatchRequest `json:"requests"`
            Endpoint         string               `json:"endpoint"`
            CompletionWindow string               `json:"completion_window"`
        }
        if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxAdminBodySize)).Decode(&req); err != nil {
            http.Error(w, `{"error":{"message":"Invalid request body","type":"invalid_request"}}`, http.StatusBadRequest)
            return
        }
        // #173: batch worker restored (internal/server/batch_worker.go) —
        // submissions are persisted and drained by startBatchWorker, each
        // request looping back through the same mux/middleware chain as
        // client traffic. Disabled when batch.enabled=false (501 again).
        if !s.cfg.Config.Batch.Enabled {
            slog.Warn("batch create rejected: batch.enabled=false",
                "endpoint", req.Endpoint, "requests", len(req.Requests))
            writeJSON(w, http.StatusNotImplemented, map[string]interface{}{
                "error": map[string]interface{}{
                    "message": "batch execution is disabled (batch.enabled=false). Enable it in config or use individual /v1/chat/completions requests.",
                    "type":   "not_implemented",
                },
            })
            return
        }
        if len(req.Requests) == 0 {
            http.Error(w, `{"error":{"message":"requests must not be empty","type":"invalid_request"}}`, http.StatusBadRequest)
            return
        }
        b, err := s.store.CreateBatch(req.Requests, req.Endpoint, req.CompletionWindow)
        if err != nil {
            http.Error(w, fmt.Sprintf(`{"error":{"message":"%s","type":"server_error"}}`, err.Error()), http.StatusInternalServerError)
            return
        }
        slog.Info("batch created", "batch_id", b.ID, "requests", len(req.Requests), "endpoint", req.Endpoint)
        writeJSON(w, http.StatusOK, b)
    case http.MethodGet:
        batches, err := s.store.ListBatches()
        if err != nil {
            http.Error(w, fmt.Sprintf(`{"error":{"message":"%s","type":"server_error"}}`, err.Error()), http.StatusInternalServerError)
            return
        }
        writeJSON(w, http.StatusOK, batches)
    default:
        http.Error(w, `{"error":{"message":"Method not allowed","type":"invalid_request"}}`, http.StatusMethodNotAllowed)
    }
}

func (s *Server) handleBatchCRUD(w http.ResponseWriter, r *http.Request) {
    id := strings.TrimPrefix(r.URL.Path, "/v1/batches/")
    if id == "" {
        http.Error(w, `{"error":{"message":"Batch ID required","type":"invalid_request"}}`, http.StatusBadRequest)
        return
    }
    switch r.Method {
    case http.MethodGet:
        b, err := s.store.GetBatch(id)
        if err != nil {
            http.Error(w, fmt.Sprintf(`{"error":{"message":"%s","type":"not_found"}}`, err.Error()), http.StatusNotFound)
            return
        }
        writeJSON(w, http.StatusOK, b)
    case http.MethodPost:
        if strings.HasSuffix(r.URL.Path, "/cancel") {
            b, err := s.store.CancelBatch(id)
            if err != nil {
                http.Error(w, fmt.Sprintf(`{"error":{"message":"%s","type":"invalid_request"}}`, err.Error()), http.StatusBadRequest)
                return
            }
            writeJSON(w, http.StatusOK, b)
            return
        }
        http.Error(w, `{"error":{"message":"Unknown action","type":"invalid_request"}}`, http.StatusBadRequest)
    default:
        http.Error(w, `{"error":{"message":"Method not allowed","type":"invalid_request"}}`, http.StatusMethodNotAllowed)
    }
}
