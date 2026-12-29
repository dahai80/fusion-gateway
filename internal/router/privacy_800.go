package router

// RFC-012 stage 2b (gateway#800): privacy allowed-backend-set enforcement +
// routing receipt. The allowed set is computed FIRST from the request's
// privacy pin (self-declared local-only) and taint flag (trusted callers
// only); a cloud decision for a cloud-excluded request is converted to a
// trusted-LAN cluster pick or an explicit 429 reject — never a cloud egress.
// The receipt records decision + rejected-candidate reasons, metadata only
// (never prompt content, enforced by struct shape in Test800ReceiptNoPrompt).

import (
    "context"
    "log/slog"
    "net/http"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/middleware"
    "github.com/fusion-gateway/fusion-gateway/internal/tokenizer"
)

// privacyPin carries the per-request privacy constraints resolved in the
// server layer and read by the engine from the request context. Both flags
// are evaluated fresh on every Decide call — retries re-run the whole gate,
// nothing is cached (#800: re-executing privacy checks on retries).
type privacyPin struct {
    LocalOnly bool
    Tainted   bool
}

type privacyPinCtxKey struct{}

// withPrivacyPin carries the parsed pin into the engine.
func withPrivacyPin(ctx context.Context, pin privacyPin) context.Context {
    return context.WithValue(ctx, privacyPinCtxKey{}, pin)
}

// WithPrivacyPin is the server-layer constructor: attach the parsed privacy
// headers (parsePrivacyPin in the server package) to the request context so
// Decide can resolve the allowed set. Trust for the taint flag is decided
// inside the engine from the authenticated principal.
func WithPrivacyPin(ctx context.Context, localOnly, tainted bool) context.Context {
    return withPrivacyPin(ctx, privacyPin{LocalOnly: localOnly, Tainted: tainted})
}

func privacyFromCtx(ctx context.Context) privacyPin {
    pin, _ := ctx.Value(privacyPinCtxKey{}).(privacyPin)
    return pin
}

// PrivacyCloudAllowed reports whether the request's privacy pin leaves the
// public cloud inside the allowed backend set (#800). The qualified-model
// lock (plan §13.2) overrides engine decisions AFTER Decide, so it must
// re-check the allowed set before pinning local→cloud — same trust rules
// (taint honored only from trusted callers) apply.
func PrivacyCloudAllowed(ctx context.Context, cfg *config.ConfigSnapshot) bool {
    if snap := config.SnapshotFromContext(ctx); snap != nil {
        cfg = snap
    }
    return resolveAllowedSet(ctx, privacyFromCtx(ctx), cfg).Cloud
}

// ReceiptEntry is one line of the routing receipt: a candidate backend class
// and why it was kept or dropped. Metadata only by construction — there is
// no field that could carry prompt or completion content.
type ReceiptEntry struct {
    Candidate string `json:"candidate"`
    Verdict   string `json:"verdict"` // "picked" | "rejected" | "converted"
    Reason    string `json:"reason"`
}

// allowedSet is the privacy prefilter verdict (#800: allowed backend set
// FIRST, then health/affinity/congestion/capability within it).
type allowedSet struct {
    Cloud bool
    LAN   bool
}

// resolveAllowedSet computes the set from the pin and the config snapshot.
// local-only is honored from any authenticated caller (a self-restriction —
// the caller can only narrow its own routing). tainted is honored ONLY from
// trusted callers (master key or correlation.trusted_task_keys — same trust
// plane as the #790 task context); an untrusted taint flag is dropped with a
// debug trace. Both flags permanently exclude the public cloud; trusted LAN
// stays selectable within the same trust boundary (the distributed.peers
// whitelist is that boundary) unless allow_trusted_lan=false.
func resolveAllowedSet(ctx context.Context, pin privacyPin, cfg *config.ConfigSnapshot) allowedSet {
    set := allowedSet{Cloud: true, LAN: true}
    if !cfg.Config.Routing.PrivacyConstraints.Enabled {
        return set
    }
    effective := pin
    if pin.Tainted {
        keyName := "anonymous"
        isMaster := false
        if kc := middleware.GetAuthKeyConfig(ctx); kc != nil {
            if kc.Name != "" {
                keyName = kc.Name
            }
            isMaster = kc.Name == "master" || middleware.IsMasterKey(ctx)
        }
        if !taskTrustedName(keyName, isMaster, cfg.Config.Correlation.TrustedTaskKeys) {
            slog.Debug("data-taint flag ignored from untrusted caller",
                "key", keyName)
            effective.Tainted = false
        }
    }
    if effective.LocalOnly || effective.Tainted {
        set.Cloud = false
        set.LAN = cfg.Config.Routing.PrivacyConstraints.AllowTrustedLAN
    }
    return set
}

// taskTrustedName mirrors the #790 task-trust rule (master key or a key
// whitelisted in correlation.trusted_task_keys) without reaching into the
// server package.
func taskTrustedName(keyName string, isMaster bool, trustedKeys []string) bool {
    if isMaster || keyName == "master" {
        return true
    }
    for _, k := range trustedKeys {
        if k == keyName {
            return true
        }
    }
    return false
}

// privacyReceiptSeed seeds the receipt with the allowed-set verdicts so the
// final pick is always traceable to a prefilter decision (#800).
func privacyReceiptSeed(pin privacyPin, set allowedSet) []ReceiptEntry {
    var entries []ReceiptEntry
    if !set.Cloud {
        reason := "local_only_pin"
        if pin.Tainted {
            reason = "tainted_data"
        }
        entries = append(entries, ReceiptEntry{
            Candidate: "cloud",
            Verdict:   "rejected",
            Reason:    reason + " — permanently excluded from public network",
        })
    }
    if !set.LAN {
        entries = append(entries, ReceiptEntry{
            Candidate: "cluster",
            Verdict:   "rejected",
            Reason:    "allow_trusted_lan=false — pinned to the local node",
        })
    }
    return entries
}

// backendRatesFor resolves the pricing entry for a decision's backend:
// the exact name first (cluster decisions price under "cluster"), then
// the bare backend class so a single local/cluster rate covers all its
// nodes (#800).
func backendRatesFor(cfg *config.ConfigSnapshot, decision *RouteDecision) (config.BackendPrice, bool) {
    if cfg == nil || decision == nil {
        return config.BackendPrice{}, false
    }
    rates := cfg.Config.Pricing.BackendRates
    if len(rates) == 0 {
        return config.BackendPrice{}, false
    }
    name := string(decision.Backend)
    if decision.NodeID != "" {
        name = "cluster"
    }
    if p, ok := rates[name]; ok {
        return p, true
    }
    p, ok := rates[string(decision.Backend)]
    return p, ok
}

// backendPriced reports whether the decision's backend has any pricing
// entry (token rates or a GPU-seconds rate). Unpriced backends are marked
// in the receipt and excluded from automatic cost comparison (#800).
func backendPriced(cfg *config.ConfigSnapshot, decision *RouteDecision) bool {
    p, ok := backendRatesFor(cfg, decision)
    return ok && (p.InputPerMTok > 0 || p.OutputPerMTok > 0 || p.GPURatePerSec > 0)
}

// EstimateBackendCostUSD (#804) is the RFC-012 equivalent-cost formula:
// token-style backends price uncached input, cached input, and output per
// million tokens; GPU-style backends price wall-clock GPU seconds. A
// backend may carry both styles; each contributes when its rate is set.
// cachedTokens is the prompt-cache-hit subset of inputTokens — clamped to
// [0, inputTokens]. 0 gives the legacy uncached-only price.
func EstimateBackendCostUSD(p config.BackendPrice, inputTokens, cachedTokens, outputTokens int, gpuSeconds float64) float64 {
    cost := 0.0
    if p.InputPerMTok > 0 || p.CachedInputPerMTok > 0 || p.OutputPerMTok > 0 {
        if cachedTokens < 0 || cachedTokens > inputTokens {
            cachedTokens = inputTokens
        }
        // A backend without an explicit cached rate bills cache reads at
        // the full input rate (#804) — cached tokens never price as free.
        cacheRate := p.CachedInputPerMTok
        if cacheRate == 0 {
            cacheRate = p.InputPerMTok
        }
        uncached := inputTokens - cachedTokens
        cost += float64(uncached) * p.InputPerMTok / 1e6
        cost += float64(cachedTokens) * cacheRate / 1e6
        cost += float64(outputTokens) * p.OutputPerMTok / 1e6
    }
    if p.GPURatePerSec > 0 {
        cost += gpuSeconds * p.GPURatePerSec
    }
    return cost
}

// estimatePickedCost (#804): pre-dispatch equivalent-cost estimate for the
// picked backend from the tokenizer budget (input + predicted output).
// Only token-rate backends get a number — GPU-rate backends price against
// wall seconds that only exist post-dispatch. Cached tokens are unknown
// before dispatch, so the estimate uses 0 (a conservative upper bound);
// the cached rate still shapes comparison once a caller supplies the hit
// count via EstimateBackendCostUSD. Returns 0 when unpriced or GPU-only.
func estimatePickedCost(ctx context.Context, cfg *config.ConfigSnapshot, decision *RouteDecision) float64 {
    p, ok := backendRatesFor(cfg, decision)
    if !ok {
        return 0
    }
    if p.InputPerMTok == 0 && p.CachedInputPerMTok == 0 && p.OutputPerMTok == 0 {
        return 0
    }
    in, out := 0, 0
    if budget, ok := tokenizer.BudgetFromContext(ctx); ok {
        in, out = budget.InputTokens, budget.PredictOutputTokens
    }
    return EstimateBackendCostUSD(p, in, 0, out, 0)
}

// enforcePrivacy converts a cloud (or disallowed-LAN) decision into an
// allowed-set-respecting one: trusted-LAN cluster pick when available, else
// an explicit 429 reject with Retry-After (the "queue locally" semantics —
// the client backs off and retries; it NEVER falls out of the allowed set).
// Returns the original decision unchanged when nothing violates the set.
func (e *Engine) enforcePrivacy(cfg *config.ConfigSnapshot, req *RouteRequest, pin privacyPin, decision *RouteDecision, set allowedSet, receipt *[]ReceiptEntry) *RouteDecision {
    if decision == nil || decision.Rejected {
        return decision
    }
    if decision.Backend == LocalBackend {
        return decision
    }
    if decision.NodeID != "" && set.LAN {
        return decision
    }
    if decision.Backend == CloudBackend && set.Cloud {
        return decision
    }
    // #952: the governor LAN GPU offload backend is an explicitly configured
    // remote target; it rides the Cloud side of the allowed set (allowed
    // normally, excluded under local_only/tainted where set.Cloud=false).
    if set.Cloud && cfg.Config.Governor.LanGPU.Enabled &&
        string(decision.Backend) == cfg.Config.Governor.LanGPU.BackendName {
        return decision
    }

    verdict := "cloud_excluded_by_privacy"
    if decision.NodeID != "" {
        verdict = "lan_excluded_by_privacy"
    }
    *receipt = append(*receipt, ReceiptEntry{
        Candidate: string(decision.Backend),
        Verdict:   "converted",
        Reason:    verdict,
    })

    if set.LAN {
        if d := e.tryClusterLocked(cfg, req.Model, e.snapshotWiring(), reqIsChat(req)); d != nil {
            *receipt = append(*receipt, ReceiptEntry{
                Candidate: "cluster:" + d.NodeID,
                Verdict:   "picked",
                Reason:    "privacy_trusted_lan",
            })
            d.Receipt = *receipt
            return d
        }
    }
    // No allowed node available: queue-or-reject — explicit reject with a
    // backoff window. Same retryable shape as #708/#750 (429 + Retry-After).
    retryAfter := 5
    if b, ok := e.breakers["local"]; ok {
        if ra := b.RetryAfterSeconds(); ra > 0 {
            retryAfter = ra
        }
    }
    slog.Warn("privacy constraints: no allowed backend available, rejecting",
        "model", req.Model,
        "local_only", pin.LocalOnly,
        "tainted", pin.Tainted,
        "planned_reason", decision.Reason)
    return &RouteDecision{
        Rejected:         true,
        RejectStatus:     http.StatusTooManyRequests,
        Reason:           "privacy_no_allowed_backend",
        RejectRetryAfter: retryAfter,
        Receipt:          *receipt,
    }
}
