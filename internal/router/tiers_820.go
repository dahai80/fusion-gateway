package router

// Tier contract (gateway#820): routing.tiers names model groups per tier
// of the L0-L3 ladder and the X-Fusion-Tier hint steers the decision
// deterministically. No model-driven routing — the hint is a small enum,
// unknown values are ignored with a warning, and every cloud pick still
// passes the allowed set (#800) and the cloud-model allowlist. Tier
// membership is a label: the legacy P0-P7 chain stays authoritative.

import (
    "context"
    "log/slog"
    "strings"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
)

// Tier hint values carried by X-Fusion-Tier.
const (
    TierHintAuto           = "auto"
    TierHintLocalPreferred = "local_preferred"
    TierHintAdvisor        = "advisor"
    TierHintCloudRequired  = "cloud_required"
)

type tierHintCtxKey struct{}

// WithTierHint marks the request with a validated X-Fusion-Tier value.
// Internal — set by Decide from RouteRequest.TierHint, consumed by
// tierHintDecision and rfcStagesDecision.
func WithTierHint(ctx context.Context, hint string) context.Context {
    return context.WithValue(ctx, tierHintCtxKey{}, hint)
}

func tierHintFromCtx(ctx context.Context) string {
    v, _ := ctx.Value(tierHintCtxKey{}).(string)
    return v
}

// normalizeTierHint validates the raw header value. Unknown values return
// "" (hint ignored) after a warning — a typo must never silently change
// spend behavior, and must never fail the request either.
func normalizeTierHint(raw string) string {
    hint := strings.ToLower(strings.TrimSpace(raw))
    switch hint {
    case "":
        return ""
    case TierHintAuto:
        return ""
    case TierHintLocalPreferred, TierHintAdvisor, TierHintCloudRequired:
        return hint
    default:
        slog.Warn("ignoring unknown X-Fusion-Tier hint", "hint", hint)
        return ""
    }
}

// tierHintDecision maps the hint onto a decision before the RFC stages
// and legacy chain run:
//   - cloud_required: explicit cloud pin for this request (still gated by
//     the allowed set — privacy wins, the hint can only narrow its own
//     routing upward, and the cloud-model allowlist still applies).
//   - advisor: same cloud steering, but honored only when the advisor
//     tier group (routing.tiers.l2) is configured — without a group the
//     hint has nothing concrete to steer toward and is ignored.
//
// A nil return falls through to the normal chain unchanged.
func tierHintDecision(cfg *config.ConfigSnapshot, req *RouteRequest, set allowedSet, hint string, receipt *[]ReceiptEntry) *RouteDecision {
    if hint == "" || hint == TierHintLocalPreferred {
        return nil
    }
    if hint == TierHintAdvisor && len(cfg.Config.Routing.Tiers.L2) == 0 {
        return nil
    }
    if !set.Cloud {
        *receipt = append(*receipt, ReceiptEntry{
            Candidate: "cloud",
            Verdict:   "rejected",
            Reason:    "tier_hint_privacy_gate",
        })
        return nil
    }
    if !cloudUsable(cfg, req) {
        *receipt = append(*receipt, ReceiptEntry{
            Candidate: "cloud",
            Verdict:   "rejected",
            Reason:    "tier_hint_cloud_not_usable",
        })
        return nil
    }
    reason := "tier_hint_cloud_required"
    if hint == TierHintAdvisor {
        reason = "tier_hint_advisor"
    }
    return &RouteDecision{Backend: CloudBackend, Reason: reason}
}

// tierForModel resolves the tier label of a picked model by matching the
// routing.tiers groups. Matching is by exact name or by bare name
// (provider-prefixed "vendor/model" entries match their last segment) so
// catalog aliases resolve without duplicating lists.
func tierForModel(cfg *config.ConfigSnapshot, model string) string {
    if model == "" {
        return ""
    }
    t := cfg.Config.Routing.Tiers
    groups := map[string][]string{"L0": t.L0, "L1": t.L1, "L2": t.L2, "L3": t.L3}
    for tier, models := range groups {
        for _, m := range models {
            if m == model || strings.HasSuffix(m, "/"+model) || strings.HasSuffix(model, "/"+m) {
                return tier
            }
        }
    }
    return ""
}
