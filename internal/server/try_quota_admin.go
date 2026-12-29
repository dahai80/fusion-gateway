package server

// #514: admin endpoints for the try-quota meter. Registered on the gateway
// mux inside the Admin.Enabled block (before the /admin/ SPA catch-all) with
// withAdminOnly — same protection tier as the /admin/orgs routes.

import (
    "encoding/json"
    "log/slog"
    "net/http"
    "strings"
    "time"
)

// handleTryQuotaUsage GET /admin/api/try-quota/usage — per-sub usage rows
// (day rollup, budget, override, recent calls). Empty (no meter) → [].
func (s *Server) handleTryQuotaUsage(w http.ResponseWriter, r *http.Request) {
    if r.Method != http.MethodGet {
        http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
        return
    }
    w.Header().Set("Content-Type", "application/json")
    if s.tryQuotaMeter == nil {
        w.WriteHeader(http.StatusOK)
        _ = json.NewEncoder(w).Encode([]any{})
        return
    }
    rows := s.tryQuotaMeter.Usage(time.Now(), func(sub string) int {
        return s.tryQuotaEffectiveBudget(sub)
    })
    w.WriteHeader(http.StatusOK)
    _ = json.NewEncoder(w).Encode(rows)
}

// tryQuotaEffectiveBudget resolves the per-sub budget with the full #999
// order: admin override > static sub_budgets > anon guest budget > global
// default. Shared by the usage listing and the balance-query endpoint.
func (s *Server) tryQuotaEffectiveBudget(sub string) int {
    settings := s.tryQuotaConfigSource()
    override, hasOverride := s.tryQuotaMeter.BudgetOverride(sub)
    return settings.EffectiveBudget(sub, override, hasOverride)
}

// handleTryQuotaQuery GET /admin/api/try-quota/quota?sub=... — the #999
// balance-query contract for site-side balance UI (fusion-commerce top-up
// funnel). Unknown subs report zero usage (a valid new user), never 404.
func (s *Server) handleTryQuotaQuery(w http.ResponseWriter, r *http.Request) {
    if r.Method != http.MethodGet {
        http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
        return
    }
    sub := strings.TrimSpace(r.URL.Query().Get("sub"))
    if sub == "" {
        http.Error(w, "sub is required", http.StatusBadRequest)
        return
    }
    if s.tryQuotaMeter == nil {
        http.Error(w, "try-quota meter not enabled", http.StatusServiceUnavailable)
        return
    }
    settings := s.tryQuotaConfigSource()
    window := settings.ResetWindow
    if window == "" {
        window = "daily"
    }
    used := s.tryQuotaMeter.UsedToday(sub, time.Now())
    budget := s.tryQuotaEffectiveBudget(sub)
    remaining := budget - used
    if remaining < 0 {
        remaining = 0
    }
    slog.Debug("try-quota: balance queried", "sub", sub, "used", used, "budget", budget)
    w.Header().Set("Content-Type", "application/json")
    w.WriteHeader(http.StatusOK)
    _ = json.NewEncoder(w).Encode(map[string]any{
        "sub":            sub,
        "used_in_window": used,
        "window":         window,
        "budget":         budget,
        "remaining":      remaining,
    })
}

// handleTryQuotaBudget POST /admin/api/try-quota/budget — set or clear a
// per-user daily budget override. Body: {"sub": "...", "daily_budget": N}
// (N <= 0 clears the override, falling back to try_quota.daily_token_budget).
func (s *Server) handleTryQuotaBudget(w http.ResponseWriter, r *http.Request) {
    if r.Method != http.MethodPost {
        http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
        return
    }
    if s.tryQuotaMeter == nil {
        http.Error(w, "try-quota meter not enabled", http.StatusServiceUnavailable)
        return
    }
    var req struct {
        Sub         string `json:"sub"`
        DailyBudget int    `json:"daily_budget"`
    }
    if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
        http.Error(w, "invalid request body", http.StatusBadRequest)
        return
    }
    if req.Sub == "" {
        http.Error(w, "sub is required", http.StatusBadRequest)
        return
    }
    s.tryQuotaMeter.SetBudgetOverride(req.Sub, req.DailyBudget)
    slog.Info("try-quota: budget override set", "sub", req.Sub, "daily_budget", req.DailyBudget)
    w.Header().Set("Content-Type", "application/json")
    w.WriteHeader(http.StatusOK)
    _ = json.NewEncoder(w).Encode(map[string]any{
        "sub":          req.Sub,
        "daily_budget": req.DailyBudget,
        "cleared":      req.DailyBudget <= 0,
    })
}
