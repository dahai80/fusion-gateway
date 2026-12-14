package router

// #820: tier contract tests — X-Fusion-Tier hint steering, receipt tier
// label, and local_preferred suppression of the cloud-divert stages.

import (
    "context"
    "testing"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/hardware"
)

// tierSnapshot: rfc stages on + tier groups configured.
func tierSnapshot(t *testing.T) *config.ConfigSnapshot {
    t.Helper()
    cfg := rfcSnapshot(t)
    cfg.Config.Routing.Tiers = config.TiersConfig{
        L0: []string{"qwen-mini"},
        L1: []string{"glm-local"},
        L2: []string{"glm-cloud/glm-5"},
        L3: []string{"vision-pro"},
    }
    return cfg
}

func Test820_CloudRequiredForcesCloud(t *testing.T) {
    cfg := tierSnapshot(t)
    hw := hardware.NewCollector(&cfg.Config.Hardware)
    e := NewEngine(cfg, hw)
    e.SetLocalReady(true)

    dec := e.Decide(WithTierHint(rfcCtx(cfg, 100, 10), TierHintCloudRequired),
        &RouteRequest{Model: "glm-cloud/glm-5", TierHint: TierHintCloudRequired})
    if dec == nil || dec.Backend != CloudBackend || dec.Reason != "tier_hint_cloud_required" {
        t.Fatalf("expected cloud_required steering, got %+v", dec)
    }
}

// Test820_CloudRequiredRespectsPrivacy: the hint can narrow its own
// routing upward but privacy always wins — local_only pin keeps local.
func Test820_CloudRequiredRespectsPrivacy(t *testing.T) {
    cfg := tierSnapshot(t)
    hw := hardware.NewCollector(&cfg.Config.Hardware)
    e := NewEngine(cfg, hw)
    e.SetLocalReady(true)
    cfg.Config.Routing.PrivacyConstraints.Enabled = true

    ctx := WithPrivacyPin(WithTierHint(rfcCtx(cfg, 100, 10), TierHintCloudRequired), true, false)
    dec := e.Decide(ctx, &RouteRequest{Model: "glm-cloud/glm-5", TierHint: TierHintCloudRequired})
    if dec == nil || dec.Backend != LocalBackend {
        t.Fatalf("privacy pin must outrank cloud_required hint, got %+v", dec)
    }
}

func Test820_AdvisorNeedsTierGroup(t *testing.T) {
    cfg := rfcSnapshot(t) // no tiers configured
    hw := hardware.NewCollector(&cfg.Config.Hardware)
    e := NewEngine(cfg, hw)
    e.SetLocalReady(true)

    dec := e.Decide(WithTierHint(rfcCtx(cfg, 100, 10), TierHintAdvisor),
        &RouteRequest{Model: "glm-local", TierHint: TierHintAdvisor})
    if dec == nil || dec.Reason == "tier_hint_advisor" {
        t.Fatalf("advisor hint without l2 group must be ignored, got %+v", dec)
    }

    dec = e.Decide(WithTierHint(tierCtx(tierSnapshot(t), 100, 10), TierHintAdvisor),
        &RouteRequest{Model: "glm-cloud/glm-5", TierHint: TierHintAdvisor})
    if dec == nil || dec.Reason != "tier_hint_advisor" {
        t.Fatalf("advisor hint with l2 group must steer cloud, got %+v", dec)
    }
}

func tierCtx(cfg *config.ConfigSnapshot, in, out int) context.Context {
    return rfcCtx(cfg, in, out)
}

// Test820_LocalPreferredSuppressesCongestionDivert: queue depth beyond the
// cap diverts by default; the hint keeps local (P3 suppressed via the
// stay-local marker too).
func Test820_LocalPreferredSuppressesCongestionDivert(t *testing.T) {
    cfg := tierSnapshot(t)
    hw := hardware.NewCollector(&cfg.Config.Hardware)
    hw.SetLatestForTest(hardware.HardwareMetrics{MLXRequestsWaiting: 10})
    e := NewEngine(cfg, hw)
    e.SetLocalReady(true)

    dec := e.Decide(rfcCtx(cfg, 100, 10), &RouteRequest{Model: "glm-local"})
    if dec == nil || dec.Reason != "local_congestion_queue" {
        t.Fatalf("expected congestion divert without hint, got %+v", dec)
    }

    dec = e.Decide(WithTierHint(rfcCtx(cfg, 100, 10), TierHintLocalPreferred),
        &RouteRequest{Model: "glm-local", TierHint: TierHintLocalPreferred})
    if dec == nil || dec.Backend != LocalBackend {
        t.Fatalf("local_preferred must suppress congestion divert, got %+v", dec)
    }
}

// Test820_UnknownHintIgnored: a typo must not change routing and must not
// fail the request.
func Test820_UnknownHintIgnored(t *testing.T) {
    if normalizeTierHint("cloud-required!") != "" {
        t.Fatal("unknown hint must normalize to empty")
    }
    if normalizeTierHint("") != "" || normalizeTierHint("auto") != "" {
        t.Fatal("empty/auto must normalize to empty (no steering)")
    }
    if normalizeTierHint("CLOUD_REQUIRED") != TierHintCloudRequired {
        t.Fatal("hint must be case-insensitive")
    }
}

func Test820_TierForModel(t *testing.T) {
    cfg := tierSnapshot(t)
    cases := map[string]string{
        "glm-cloud/glm-5": "L2",
        "glm-local":       "L1",
        "vendor/qwen-mini": "L0",
        "unknown-model":   "",
        "":                "",
    }
    for model, want := range cases {
        if got := tierForModel(cfg, model); got != want {
            t.Errorf("tierForModel(%q) = %q, want %q", model, got, want)
        }
    }
}
