package router

// RFC-012 stages 2-4 (gateway#805): the decision stages that run between
// the privacy allowed-set gate (#800) and the legacy P0-P7 chain. Order
// follows the RFC decision tree: capability escalation, harness DEGRADE,
// local congestion divert, warm-prefix affinity, and the 32-64K
// default-stay-local band (a context marker that suppresses the P3
// token-budget divert, not a decision of its own). Every stage is gated by
// routing.rfc_stages.enabled (default off = byte-identical legacy chain),
// consults the allowed set so a stage never selects a backend the privacy
// gate excluded, and records its verdicts on the routing receipt.

import (
    "context"
    "log/slog"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/hardware"
    "github.com/fusion-gateway/fusion-gateway/internal/tokenizer"
)

// warmPrefixCap bounds the per-space warm-prefix memory. At the cap the
// table resets — a disclosed-coverage event (logged), never unbounded
// growth; spaces repopulate from the next responses.
const warmPrefixCap = 4096

type warmKey struct {
    space string
    model string
}

type rfcStayLocalCtxKey struct{}

// WithRFCStayLocal marks the request as inside the RFC 32-64K default
// stay-local band: the legacy token-budget divert (P3) is suppressed for
// it. Internal — set by rfcStagesDecision, consumed by decideLocked.
func WithRFCStayLocal(ctx context.Context) context.Context {
    return context.WithValue(ctx, rfcStayLocalCtxKey{}, true)
}

func rfcStayLocalFromCtx(ctx context.Context) bool {
    v, ok := ctx.Value(rfcStayLocalCtxKey{}).(bool)
    return ok && v
}

// RecordWarmPrefix stores the prompt-cache hit size reported by the last
// response for a (session, model) pair. Fed from the server layer after
// usage is known (#421 CachedTokens); the next request for the same
// session sticks to local while the warm KV prefix exceeds
// rfc_stages.warm_prefix_min_tokens.
func (e *Engine) RecordWarmPrefix(spaceID, model string, cachedTokens int64) {
    if spaceID == "" || model == "" {
        return
    }
    e.warmMu.Lock()
    defer e.warmMu.Unlock()
    if e.warmPrefix == nil {
        e.warmPrefix = make(map[warmKey]int64)
    }
    if len(e.warmPrefix) >= warmPrefixCap {
        if _, exists := e.warmPrefix[warmKey{spaceID, model}]; !exists {
            e.warmPrefix = make(map[warmKey]int64)
            slog.Debug("warm prefix table reset at cap", "cap", warmPrefixCap)
        }
    }
    e.warmPrefix[warmKey{spaceID, model}] = cachedTokens
}

func (e *Engine) warmPrefixFor(spaceID, model string) int64 {
    e.warmMu.RLock()
    defer e.warmMu.RUnlock()
    return e.warmPrefix[warmKey{spaceID, model}]
}

// localUsable reports whether the local backend could serve this request
// right now: local-ready signal up, local breaker not open, and the model
// either loaded or unrestricted. A stage decision bypasses the legacy P0
// breaker check, so it must re-check what it skips.
func (e *Engine) localUsable(cfg *config.ConfigSnapshot, req *RouteRequest, snap routeSnapshot) bool {
    if !snap.localReady {
        return false
    }
    if b, ok := e.breakers["local"]; ok && b.IsOpen() {
        return false
    }
    if snap.localModels != nil {
        if models := snap.localModels(); len(models) > 0 && req.Model != "" && !models[req.Model] {
            // a model not resident locally cannot be warm-pinned to local;
            // an unloaded local-exclusive or allowlist-missed model is a
            // doomed local route (same fail-fast rule as P0.15/#757).
            if localExclusiveDecision(cfg, req, snap) != nil {
                return false
            }
            if !modelAllowedByCloudList(req.Model, cfg.Config.Routing.CloudModels) {
                return false
            }
        }
    }
    return true
}

// cloudUsable mirrors localUsable for stage cloud picks: the cloud-model
// allowlist must admit the model and the cloud breaker must be closed.
func cloudUsable(cfg *config.ConfigSnapshot, req *RouteRequest) bool {
    if !modelAllowedByCloudList(req.Model, cfg.Config.Routing.CloudModels) {
        return false
    }
    return true
}

// congested reads the latest fusion-mlx scrape: scheduler waiting depth at
// or above the configured cap, TTFT p95 above the threshold, or the
// training-active gauge set (fusion-mlx#1943).
func congested(cfg *config.ConfigSnapshot, hw *hardware.Collector) (bool, string) {
    if hw == nil {
        return false, ""
    }
    st := cfg.Config.Routing.RFCStages
    depth := st.CongestionQueueDepth
    if depth <= 0 {
        depth = 4
    }
    ttft := st.CongestionTTFTThresholdSecs
    if ttft <= 0 {
        ttft = 5
    }
    m := hw.Latest()
    if st.DivertOnTrainingActive && m.MLXTrainingActive {
        return true, "local_congestion_training"
    }
    if m.MLXRequestsWaiting >= depth {
        return true, "local_congestion_queue"
    }
    if m.MLXTTFTP95Seconds >= ttft {
        return true, "local_congestion_ttft"
    }
    return false, ""
}

// rfcStagesDecision runs RFC-012 stages 2-4 after the allowed-set gate.
// Returns (decision, ctx): a non-nil decision short-circuits the legacy
// chain (privacy is still enforced on it by the caller); the returned ctx
// may carry the stay-local band marker even when the decision is nil.
func (e *Engine) rfcStagesDecision(ctx context.Context, cfg *config.ConfigSnapshot, req *RouteRequest, set allowedSet, receipt *[]ReceiptEntry) (*RouteDecision, context.Context) {
    st := cfg.Config.Routing.RFCStages
    if !st.Enabled {
        return nil, ctx
    }
    if req.Type == RequestTypeEmbedding || req.Type == RequestTypeRerank {
        return nil, ctx
    }
    snap := e.snapshotWiring()

    budget, hasBudget := tokenizer.BudgetFromContext(ctx)
    escal := st.EscalationContextTokens
    if escal <= 0 {
        escal = 65536
    }
    band := st.StayLocalBandMinTokens
    if band <= 0 {
        band = 32768
    }

    // Default-stay-local band (RFC stage 4 low half): 32-64K contexts stay
    // local — the token-budget divert is suppressed for them downstream.
    if hasBudget && budget.InputTokens >= band && budget.InputTokens < escal {
        ctx = WithRFCStayLocal(ctx)
    }

    // #820: local_preferred hint outranks the cloud-divert stages (4a/4b/3)
    // — the caller explicitly asked to keep this request on the local
    // ladder. Protective overload stages (P1/P1.5/P2) still apply in the
    // legacy chain, and privacy still wins unconditionally; only the
    // opportunistic cost/latency diverts are suppressed. The warm-prefix
    // affinity stage below still runs (it pins local, same direction).
    if tierHintFromCtx(ctx) == TierHintLocalPreferred {
        return nil, ctx
    }

    // Stage 4a: capability escalation — predicted context beyond the local
    // attention knee goes to cloud when the cloud is in the allowed set.
    if hasBudget && budget.InputTokens >= escal && set.Cloud && cloudUsable(cfg, req) {
        *receipt = append(*receipt, ReceiptEntry{
            Candidate: "local",
            Verdict:   "rejected",
            Reason:    "context_capability_escalation",
        })
        slog.Info("rfc stage: capability escalation to cloud",
            "model", req.Model, "input_tokens", budget.InputTokens, "threshold", escal)
        return &RouteDecision{Backend: CloudBackend, Reason: "context_capability_escalation"}, ctx
    }

    // Stage 4b: harness DEGRADE transition — the calling harness reports it
    // is past the local model's competence (repeated local failures) and
    // asks for a stronger model.
    if req.HarnessState == "degrade" && set.Cloud && cloudUsable(cfg, req) {
        *receipt = append(*receipt, ReceiptEntry{
            Candidate: "local",
            Verdict:   "rejected",
            Reason:    "harness_degrade_escalation",
        })
        slog.Info("rfc stage: harness DEGRADE escalation to cloud", "model", req.Model)
        return &RouteDecision{Backend: CloudBackend, Reason: "harness_degrade_escalation"}, ctx
    }

    // Stage 3: local congestion divert — fusion-mlx waiting queue, TTFT
    // p95, or the training-active gauge sends interactive requests to
    // cloud/cluster.
    if bad, why := congested(cfg, e.hwCollector); bad && set.Cloud && cloudUsable(cfg, req) && e.localUsable(cfg, req, snap) {
        *receipt = append(*receipt, ReceiptEntry{
            Candidate: "local",
            Verdict:   "rejected",
            Reason:    why,
        })
        slog.Info("rfc stage: local congestion divert", "model", req.Model, "reason", why,
            "waiting", e.hwCollector.Latest().MLXRequestsWaiting,
            "ttft_p95", e.hwCollector.Latest().MLXTTFTP95Seconds)
        return &RouteDecision{Backend: CloudBackend, Reason: why}, ctx
    }

    // Stage 2: warm-prefix affinity — a session with a large warm KV prefix
    // on local fusion-mlx sticks to it; switching would drop the prefix and
    // pay a full re-prefill on the next turn. The local node is always
    // inside the allowed set (privacy excludes cloud / LAN-cluster, not the
    // local node), so no set check is needed here. #823: deadline requests
    // skip the pin — latency outranks cache warmth.
    if req.SpaceID != "" && req.Model != "" && !deadlineActive(cfg, req) {
        cached := e.warmPrefixFor(req.SpaceID, req.Model)
        if cached > st.WarmPrefixMinTokens && e.localUsable(cfg, req, snap) {
            *receipt = append(*receipt, ReceiptEntry{
                Candidate: "cloud",
                Verdict:   "rejected",
                Reason:    "warm_prefix_affinity",
            })
            slog.Info("rfc stage: warm-prefix affinity pins local",
                "model", req.Model, "space_id", req.SpaceID, "cached_tokens", cached)
            return &RouteDecision{Backend: LocalBackend, Reason: "warm_prefix_affinity"}, ctx
        }
    }

    return nil, ctx
}
