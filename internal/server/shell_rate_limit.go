package server

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/fusion-gateway/fusion-gateway/internal/adapter"
	"github.com/fusion-gateway/fusion-gateway/internal/config"
	"github.com/fusion-gateway/fusion-gateway/internal/middleware"
)

// Issue #586: the shell chat plane enforced the tenant model policy but had
// NO usage controls — no RPM, no TPM, no daily quota. The /v1 key-plane
// RateLimit middleware deliberately skips shell-session principals (#216:
// they carry no API key), so the gate lives here, keyed by shell user +
// tenant. Reuses the shared middleware.RateLimiter windows so /v1 and shell
// traffic share one implementation; the daily token window is a separate
// in-memory counter (resets at UTC midnight and on restart — v1 contract,
// documented on the config field).

// shellDailyTokens is the in-memory per-user-per-day token ledger.
type shellDailyTokens struct {
	mu   sync.Mutex
	day  string
	used map[string]int
}

func newShellDailyTokens() *shellDailyTokens {
	return &shellDailyTokens{day: time.Now().UTC().Format("2006-01-02"), used: map[string]int{}}
}

// allow records spend under today's UTC window against dailyCap; false when
// the request would push the user past the cap (nothing recorded on denial —
// a rejected request must not burn quota). The cap is a per-call argument so
// a hot-reloaded config value takes effect without rebuilding the ledger.
func (d *shellDailyTokens) allow(key string, dailyCap, tokens int) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	today := time.Now().UTC().Format("2006-01-02")
	if today != d.day {
		d.day = today
		d.used = map[string]int{}
	}
	if dailyCap <= 0 {
		return true
	}
	if d.used[key]+tokens > dailyCap {
		return false
	}
	d.used[key] += tokens
	return true
}

// record adds usage to the ledger unconditionally (day roll included). Used
// for post-response output accounting: admission charged the estimated input
// tokens via allow; the completion tokens reported by the upstream are
// charged here after the response finishes, so a user can no longer ride a
// 50万/day input-only ledger with unbounded output. Overrun within the single
// in-flight response is accepted by design — the next admission sees the
// accumulated total.
func (d *shellDailyTokens) record(key string, tokens int) {
	if tokens <= 0 {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	today := time.Now().UTC().Format("2006-01-02")
	if today != d.day {
		d.day = today
		d.used = map[string]int{}
	}
	d.used[key] += tokens
}

// usedFor returns the caller's recorded token spend and the UTC day window
// it belongs to (0 before the first request of the day). Read side of the
// ledger for the /api/v1/shell/usage own-data endpoint (#780).
func (d *shellDailyTokens) usedFor(key string) (int, string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.used[key], d.day
}

// rollDay force-advances the window (test hook; production resets are driven
// by the real clock inside allow).
func (d *shellDailyTokens) rollDay(day string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.day = day
	d.used = map[string]int{}
}

// dailyTokens returns the daily ledger, lazily constructing it. Production
// servers build it in New(); the lazy path exists because tests assemble
// Server literals directly. First-request construction racing is benign:
// both candidates are empty ledgers, exactly the post-restart state.
func (s *Server) dailyTokens() *shellDailyTokens {
	if s.shellDaily == nil {
		s.shellDaily = newShellDailyTokens()
	}
	return s.shellDaily
}

// enforceShellRateLimit applies web_shell.rate_limit to a shell-session chat
// request. Always true when the gate is disabled or the caller is not a shell
// session (/v1 key-plane traffic keeps its own middleware). On denial the
// response is written and false returned: 429 rate_limit_error for RPM/TPM,
// 402 insufficient_quota for the daily token cap (the OpenAI convention the
// identity key plane already surfaces to clients).
func (s *Server) enforceShellRateLimit(w http.ResponseWriter, r *http.Request, snap *config.ConfigSnapshot, inputTokens int) bool {
	claims := shellClaimsFrom(r.Context())
	if claims.Sub == "" || snap == nil || !snap.Config.Shell.RateLimit.Enabled {
		return true
	}
	rl := snap.Config.Shell.RateLimit
	tenant := claims.TenantID
	if tenant == "" {
		tenant = "local"
	}
	key := claims.Sub + "@" + tenant

	reservation := middleware.NewAdmissionReservation()
	if !s.rateLimiter.ReserveRPM(reservation, "shell:"+key, rl.RPM) {
		slog.Warn("shell chat rate limited (RPM)", "user", claims.Sub, "tenant", tenant, "rpm", rl.RPM, "path", r.URL.Path)
		w.Header().Set("Retry-After", "1")
		w.Header().Set("X-RateLimit-Remaining", "0")
		http.Error(w, `{"error":{"message":"Shell chat rate limit exceeded (RPM)","type":"rate_limit_error"}}`, http.StatusTooManyRequests)
		return false
	}
	if !s.rateLimiter.ReserveTPM(reservation, "shell:"+key, rl.TPM, inputTokens) {
		// Mirror the key plane's B12 rule: a TPM rejection must not also burn
		// the RPM slot, or a concurrent request's newer RPM reservation.
		s.rateLimiter.RollbackReservation(reservation)
		slog.Warn("shell chat rate limited (TPM)", "user", claims.Sub, "tenant", tenant, "tpm", rl.TPM, "tokens", inputTokens, "path", r.URL.Path)
		w.Header().Set("Retry-After", "1")
		w.Header().Set("X-RateLimit-Remaining", "0")
		http.Error(w, `{"error":{"message":"Shell chat rate limit exceeded (TPM)","type":"rate_limit_error"}}`, http.StatusTooManyRequests)
		return false
	}
	if rl.DailyTokens > 0 && inputTokens > 0 {
		if !s.dailyTokens().allow(key, rl.DailyTokens, inputTokens) {
			slog.Warn("shell chat daily token quota exceeded", "user", claims.Sub, "tenant", tenant, "daily_tokens", rl.DailyTokens, "tokens", inputTokens, "path", r.URL.Path)
			http.Error(w, `{"error":{"message":"Shell chat daily token quota exceeded","type":"insufficient_quota"}}`, http.StatusPaymentRequired)
			return false
		}
	}
	return true
}

// clampShellMaxTokens (#779 phase 1) bounds the per-response output budget
// for shell-session chat requests. A request without max_tokens defaults to
// web_shell.rate_limit.max_output_tokens; one above the cap is clamped down.
// The #586 daily ledger meters input at admission and output after the
// response (#780) — but output accounting cannot bound an unbounded
// completion in flight, so the clamp closes the remaining hole at the
// request. Cap 0 = off; non-shell requests keep the #528 semantics (no
// max_tokens means no clamp).
func (s *Server) clampShellMaxTokens(ctx context.Context, req *adapter.ChatRequest) {
	claims := shellClaimsFrom(ctx)
	if claims.Sub == "" {
		return
	}
	snap := s.cfg
	if snap == nil || !snap.Config.Shell.RateLimit.Enabled {
		return
	}
	shellCap := snap.Config.Shell.RateLimit.MaxOutputTokens
	if shellCap <= 0 {
		return
	}
	if req.MaxTokens == nil {
		req.MaxTokens = &shellCap
		slog.Info("shell chat max_tokens defaulted to configured cap", "user", claims.Sub, "cap", shellCap)
		return
	}
	if *req.MaxTokens > shellCap {
		slog.Info("clamping shell chat max_tokens to configured cap", "user", claims.Sub, "requested", *req.MaxTokens, "cap", shellCap)
		*req.MaxTokens = shellCap
	}
}
