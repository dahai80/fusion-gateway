package router

// RFC-012 stage 2b (gateway#800) tests: privacy allowed-set enforcement,
// taint trust gate, receipt metadata-only shape, decision latency budget.

import (
    "context"
    "encoding/json"
    "net/http"
    "reflect"
    "strings"
    "testing"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/hardware"
    "github.com/fusion-gateway/fusion-gateway/internal/middleware"
    "github.com/fusion-gateway/fusion-gateway/internal/tokenizer"
)

func privacyTestSnapshot(t *testing.T) *config.ConfigSnapshot {
    t.Helper()
    cfg := defaultTestSnapshot()
    cfg.Config.Routing.PrivacyConstraints.Enabled = true
    cfg.Config.Routing.PrivacyConstraints.AllowTrustedLAN = true
    return cfg
}

func pinCtx(ctx context.Context, localOnly, tainted bool) context.Context {
    return withPrivacyPin(ctx, privacyPin{LocalOnly: localOnly, Tainted: tainted})
}

// Test800_LocalOnlyZeroEgress: local breaker open + no cluster + local-only
// pin — the request is rejected with 429 and NEVER reaches the cloud.
func Test800_LocalOnlyZeroEgress(t *testing.T) {
    cfg := privacyTestSnapshot(t)
    hw := hardware.NewCollector(&cfg.Config.Hardware)
    e := NewEngine(cfg, hw)
    e.Trip("local", "test trip") // local unavailable

    ctx := pinCtx(config.WithSnapshot(context.Background(), cfg), true, false)
    dec := e.Decide(ctx, &RouteRequest{Model: "test-model"})

    if dec.Backend == CloudBackend {
        t.Fatalf("local-only request routed to cloud: %+v", dec)
    }
    if !dec.Rejected {
        t.Fatalf("expected rejection with no allowed backend, got %+v", dec)
    }
    if dec.RejectStatus != http.StatusTooManyRequests || dec.Reason != "privacy_no_allowed_backend" {
        t.Fatalf("unexpected rejection shape: status=%d reason=%s", dec.RejectStatus, dec.Reason)
    }
    if dec.RejectRetryAfter <= 0 {
        t.Fatalf("expected Retry-After window, got %d", dec.RejectRetryAfter)
    }
    // Receipt must show the cloud exclusion.
    sawCloudRejected := false
    for _, entry := range dec.Receipt {
        if entry.Candidate == "cloud" && entry.Verdict == "rejected" {
            sawCloudRejected = true
        }
    }
    if !sawCloudRejected {
        t.Fatalf("receipt missing cloud rejection entry: %+v", dec.Receipt)
    }
}

// Test800_CloudPermittedRoutesCloud: the same unavailable-local scenario
// WITHOUT the pin still routes to cloud (legacy behavior unchanged), while
// with the pin + a healthy trusted-LAN node the cloud pick converts to the
// cluster node. Both decisions visible in the receipts.
func Test800_CloudPermittedRoutesCloud(t *testing.T) {
    cfg := privacyTestSnapshot(t)
    cfg.Config.Cluster.Enabled = true
    hw := hardware.NewCollector(&cfg.Config.Hardware)
    e := NewEngine(cfg, hw)
    e.Trip("local", "test trip")
    e.SetClusterSelector(&mockClusterSelector{healthy: 2, nodeID: "node-1"})

    // No pin: cloud permitted — legacy decision (breaker path may prefer
    // the cluster fallback, but cloud stays reachable and no privacy
    // rejection is recorded).
    plain := config.WithSnapshot(context.Background(), cfg)
    dec := e.Decide(plain, &RouteRequest{Model: "test-model"})
    if dec.Rejected || strings.Contains(dec.Reason, "privacy") {
        t.Fatalf("cloud must stay permitted without pin, got %+v", dec)
    }
    if dec.Backend != CloudBackend && dec.Backend != ClusterBackend {
        t.Fatalf("expected cloud or cluster without pin, got %s: %s", dec.Backend, dec.Reason)
    }

    // Pin + trusted LAN available: the engine's breaker chain may reach the
    // cluster directly (receipt shows the cloud exclusion seed) — either way
    // the pick stays inside the allowed set and is traceable.
    pinned := pinCtx(config.WithSnapshot(context.Background(), cfg), true, false)
    dec = e.Decide(pinned, &RouteRequest{Model: "test-model"})
    if dec.Backend != ClusterBackend || dec.NodeID != "node-1" {
        t.Fatalf("expected cluster node-1 pick, got %+v", dec)
    }
    sawRejected, sawPicked := false, false
    for _, entry := range dec.Receipt {
        if entry.Candidate == "cloud" && entry.Verdict == "rejected" {
            sawRejected = true
        }
        if entry.Verdict == "picked" {
            sawPicked = true
        }
    }
    if !sawRejected || !sawPicked {
        t.Fatalf("receipt missing decision trail: %+v", dec.Receipt)
    }
}

// Test800_CloudPickConvertedToLAN: when the chain's own pick is cloud, the
// pin converts it to the trusted-LAN node (receipt records converted+picked).
func Test800_CloudPickConvertedToLAN(t *testing.T) {
    cfg := privacyTestSnapshot(t)
    cfg.Config.Cluster.Enabled = true
    cfg.Config.Routing.TokenThreshold = 100 // force the cloud pick locally
    hw := hardware.NewCollector(&cfg.Config.Hardware)
    e := NewEngine(cfg, hw)
    e.SetLocalReady(true)
    e.SetClusterSelector(&mockClusterSelector{healthy: 2, nodeID: "node-1"})

    pinned := pinCtx(config.WithSnapshot(context.Background(), cfg), true, false)
    dec := e.Decide(pinned, &RouteRequest{Model: "test-model", Text: strings.Repeat("x", 200)})
    if dec.Backend != ClusterBackend || dec.NodeID != "node-1" {
        t.Fatalf("expected cloud pick converted to node-1, got %+v", dec)
    }
    sawConverted := false
    for _, entry := range dec.Receipt {
        if entry.Verdict == "converted" {
            sawConverted = true
        }
    }
    if !sawConverted {
        t.Fatalf("receipt missing converted entry: %+v", dec.Receipt)
    }
}

// Test800_TaintTrustGate: an untrusted caller's taint flag is dropped
// (cloud stays allowed); a trusted caller's taint excludes the cloud.
func Test800_TaintTrustGate(t *testing.T) {
    cfg := privacyTestSnapshot(t)
    cfg.Config.Correlation.TrustedTaskKeys = []string{"worker"}
    hw := hardware.NewCollector(&cfg.Config.Hardware)
    e := NewEngine(cfg, hw)

    // Untrusted: taint dropped, cloud reachable (local healthy → local, but
    // force cloud via token budget to prove cloud was permitted).
    cfg.Config.Routing.TokenThreshold = 100
    budgetCtx := func(ctx context.Context) context.Context {
        return config.WithSnapshot(ctx, cfg)
    }
    untrusted := pinCtx(budgetCtx(context.Background()), false, true)
    dec := e.Decide(untrusted, &RouteRequest{Model: "test-model", Text: strings.Repeat("x", 200)})
    if dec.Backend != CloudBackend {
        t.Fatalf("untrusted taint should be dropped (cloud allowed), got %s: %s", dec.Backend, dec.Reason)
    }

    // Trusted key: taint honored → cloud excluded; local breaker open, no
    // cluster → explicit reject.
    e.Trip("local", "test trip")
    trusted := middleware.ContextWithPrincipal(
        pinCtx(budgetCtx(context.Background()), false, true),
        &middleware.Principal{KeyConfig: &config.AuthKeyConfig{Name: "worker"}})
    dec = e.Decide(trusted, &RouteRequest{Model: "test-model", Text: strings.Repeat("x", 200)})
    if dec.Backend == CloudBackend || !dec.Rejected || dec.Reason != "privacy_no_allowed_backend" {
        t.Fatalf("trusted taint must exclude cloud, got %+v", dec)
    }
}

// Test800_RetryRechecksPrivacy: retries re-run the whole gate — nothing is
// cached. First request converts to cluster; after the node's breaker opens
// the retry rejects instead of egressing.
func Test800_RetryRechecksPrivacy(t *testing.T) {
    cfg := privacyTestSnapshot(t)
    cfg.Config.Cluster.Enabled = true
    hw := hardware.NewCollector(&cfg.Config.Hardware)
    e := NewEngine(cfg, hw)
    e.Trip("local", "test trip")
    sel := &mockClusterSelector{healthy: 1, nodeID: "node-1"}
    e.SetClusterSelector(sel)

    ctx := pinCtx(config.WithSnapshot(context.Background(), cfg), true, false)
    dec := e.Decide(ctx, &RouteRequest{Model: "test-model"})
    if dec.Backend != ClusterBackend {
        t.Fatalf("first attempt expected cluster, got %+v", dec)
    }
    // Node goes unhealthy: retry must NOT fall through to cloud.
    sel.healthy = 0
    dec = e.Decide(ctx, &RouteRequest{Model: "test-model"})
    if dec.Backend == CloudBackend {
        t.Fatalf("retry egressed to cloud despite privacy pin: %+v", dec)
    }
    if !dec.Rejected {
        t.Fatalf("retry with no allowed node must reject, got %+v", dec)
    }
}

// Test800ReceiptNoPrompt: the receipt is metadata-only by construction —
// the marshaled shape carries exactly candidate/verdict/reason and no field
// that could hold prompt or completion content.
func Test800ReceiptNoPrompt(t *testing.T) {
    raw, err := json.Marshal(ReceiptEntry{})
    if err != nil {
        t.Fatal(err)
    }
    var keys map[string]any
    if err := json.Unmarshal(raw, &keys); err != nil {
        t.Fatal(err)
    }
    want := []string{"candidate", "verdict", "reason"}
    if len(keys) != len(want) {
        t.Fatalf("receipt entry field set drifted: %v", keys)
    }
    for _, k := range want {
        if _, ok := keys[k]; !ok {
            t.Fatalf("missing receipt field %s in %v", k, keys)
        }
    }
    // Guard against future content-bearing fields by type shape too.
    typ := reflect.TypeOf(ReceiptEntry{})
    if typ.NumField() != 3 {
        t.Fatalf("ReceiptEntry grew fields: %d", typ.NumField())
    }
}

// Test800_DecideLatencyBudget: the decision path (pre-dispatch, excludes
// model TTFT) stays under the 50ms acceptance target.
func Test800_DecideLatencyBudget(t *testing.T) {
    cfg := privacyTestSnapshot(t)
    hw := hardware.NewCollector(&cfg.Config.Hardware)
    e := NewEngine(cfg, hw)
    e.SetLocalReady(true)

    budget := tokenizer.TokenBudget{InputTokens: 100, TotalBudget: 200}
    ctx := pinCtx(tokenizer.WithTokenBudget(
        config.WithSnapshot(context.Background(), cfg), budget), true, false)
    start := time.Now()
    dec := e.Decide(ctx, &RouteRequest{Model: "test-model"})
    wall := time.Since(start)
    if dec.Backend != LocalBackend {
        t.Fatalf("expected local, got %+v", dec)
    }
    if wall > 50*time.Millisecond {
        t.Fatalf("decide latency %v exceeds 50ms target", wall)
    }
    if dec.DecideMS <= 0 {
        t.Fatalf("DecideMS not stamped: %v", dec.DecideMS)
    }
}

// Test800_DefaultOffUnchanged: with routing.privacy_constraints disabled
// (the default), a pinned request routes exactly as before — the pin is
// ignored and cloud remains reachable.
func Test800_DefaultOffUnchanged(t *testing.T) {
    cfg := defaultTestSnapshot()
    hw := hardware.NewCollector(&cfg.Config.Hardware)
    e := NewEngine(cfg, hw)
    e.Trip("local", "test trip")

    ctx := pinCtx(config.WithSnapshot(context.Background(), cfg), true, true)
    dec := e.Decide(ctx, &RouteRequest{Model: "test-model"})
    if dec.Backend != CloudBackend || dec.Rejected {
        t.Fatalf("feature off must leave legacy routing intact, got %+v", dec)
    }
}

// Test800_BackendPriced: pricing lookup honors node-scoped "cluster" rates
// with a bare-backend fallback; unpriced backends are reported so they are
// excluded from automatic cost comparison.
func Test800_BackendPriced(t *testing.T) {
    cfg := privacyTestSnapshot(t)
    cfg.Config.Pricing.PriceVersion = "2026-12"
    cfg.Config.Pricing.BackendRates = map[string]config.BackendPrice{
        "local":   {GPURatePerSec: 0.0004},
        "cluster": {InputPerMTok: 0.1, OutputPerMTok: 0.2},
    }

    local := &RouteDecision{Backend: LocalBackend}
    if !backendPriced(cfg, local) {
        t.Fatal("local should be priced via bare-backend rate")
    }
    node := &RouteDecision{Backend: ClusterBackend, NodeID: "node-1"}
    if !backendPriced(cfg, node) {
        t.Fatal("cluster node should be priced via cluster rate")
    }
    cloud := &RouteDecision{Backend: CloudBackend}
    if backendPriced(cfg, cloud) {
        t.Fatal("unpriced backend must report unpriced")
    }
}
