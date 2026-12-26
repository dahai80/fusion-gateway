package taskpolicy

import (
    "encoding/json"
    "strings"
    "testing"

    "github.com/fusion-gateway/fusion-gateway/internal/router"
)

// TestContractScopeVocabularyPinned is the anti-drift guard for the
// auto-business v2.2.1 scope contract (see the contract block in
// taskpolicy.go): the enforced knownScopes set and the pinned
// contractScopes list must never diverge silently. A vocabulary change
// must edit both — and be mirrored in fusion-console
// businesspilot.go approvedMaterialScopes — in the same contract change.
func TestContractScopeVocabularyPinned(t *testing.T) {
    if len(knownScopes) != len(contractScopes) {
        t.Fatalf("knownScopes has %d entries but contractScopes pins %d — update the pinned contract block and its mirrors in the same change", len(knownScopes), len(contractScopes))
    }
    seen := map[string]bool{}
    for _, s := range contractScopes {
        if seen[s] {
            t.Fatalf("scope %q listed twice in contractScopes", s)
        }
        seen[s] = true
        if !knownScopes[s] {
            t.Fatalf("pinned scope %q is not enforced by knownScopes — the contract block and the enforcement set diverged", s)
        }
    }
}

func validBinding() Binding {
    return Binding{
        TenantID:        "t-1",
        RunID:           "run-1",
        PolicyVersion:   "v2.2.1",
        ModelScope:      ScopeLocalOnly,
        AllowedBackends: []string{"local"},
        MaxDailyTokens:  100000,
        NoCache:         true,
    }
}

func TestValidateFailsClosed(t *testing.T) {
    b := validBinding()
    b.NoCache = false
    if err := b.Validate(); err == nil || !strings.Contains(err.Error(), "no_cache") {
        t.Fatalf("no_cache=false must fail closed with no_cache named, got %v", err)
    }
    b = validBinding()
    b.NoCache = false
    b.ModelScope = ScopeNoLLM
    if err := b.Validate(); err == nil || !strings.Contains(err.Error(), "no_cache") {
        t.Fatalf("no_cache is mandatory for every scope, got %v", err)
    }
    for _, drop := range []string{"tenant", "run", "policy"} {
        b := validBinding()
        switch drop {
        case "tenant":
            b.TenantID = ""
        case "run":
            b.RunID = ""
        case "policy":
            b.PolicyVersion = ""
        }
        if err := b.Validate(); err == nil || !strings.Contains(err.Error(), drop) {
            t.Fatalf("empty %s must fail closed naming it, got %v", drop, err)
        }
    }
    b = validBinding()
    b.ModelScope = "yolo"
    if err := b.Validate(); err == nil || !strings.Contains(err.Error(), "model_scope") {
        t.Fatalf("unknown scope must fail closed, got %v", err)
    }
    if err := validBinding().Validate(); err != nil {
        t.Fatalf("valid binding rejected: %v", err)
    }
}

func TestNoLLMRejectsBeforeSelection(t *testing.T) {
    b := validBinding()
    b.ModelScope = ScopeNoLLM
    b.AllowedBackends = nil
    if err := b.Validate(); err != nil {
        t.Fatalf("no_llm binding must validate without backends: %v", err)
    }
    for _, backend := range []router.Backend{router.LocalBackend, router.CloudBackend, router.ClusterBackend} {
        err := CheckRoute(b, backend, "")
        if err == nil || !strings.Contains(err.Error(), "no_llm") {
            t.Fatalf("no_llm must reject %s before selection, got %v", backend, err)
        }
    }
}

func TestLocalOnlyRejectsCloudFallback(t *testing.T) {
    b := validBinding()
    if err := CheckRoute(b, router.LocalBackend, ""); err != nil {
        t.Fatalf("local backend allowed under local_only: %v", err)
    }
    err := CheckRoute(b, router.CloudBackend, "cloud-target")
    if err == nil || !strings.Contains(err.Error(), "local_only") {
        t.Fatalf("cloud fallback under local_only must reject, got %v", err)
    }
    err = CheckRoute(b, router.ClusterBackend, "")
    if err == nil || !strings.Contains(err.Error(), "local_only") {
        t.Fatalf("cluster fallback under local_only must reject, got %v", err)
    }
}

func TestLoopbackURLDoesNotProveLocalModel(t *testing.T) {
    b := validBinding()
    // A cloud decision that happens to carry a loopback-looking target is
    // still a cloud decision: classification comes from backend identity,
    // never from URL shape.
    if err := CheckRoute(b, router.CloudBackend, "http://127.0.0.1:9999/v1"); err == nil {
        t.Fatal("loopback URL must not make a cloud decision local")
    }
}

func TestExplicitRouteFallsBackOnlyToAllowedTargets(t *testing.T) {
    b := validBinding()
    b.ModelScope = ScopeExplicit
    b.AllowedBackends = []string{"local", "cloud"}
    if err := CheckRoute(b, router.LocalBackend, ""); err != nil {
        t.Fatalf("allowed backend rejected: %v", err)
    }
    if err := CheckRoute(b, router.CloudBackend, ""); err != nil {
        t.Fatalf("allowed backend rejected: %v", err)
    }
    err := CheckRoute(b, router.ClusterBackend, "")
    if err == nil || !strings.Contains(err.Error(), "allowed_backends") {
        t.Fatalf("non-allowed backend must reject naming allowed_backends, got %v", err)
    }
    b.AllowedBackends = []string{"local"}
    if err := CheckRoute(b, router.CloudBackend, ""); err == nil {
        t.Fatal("explicit fallback beyond allowed targets must reject")
    }
}

func TestScopesAutoFirstAllowAnyBackend(t *testing.T) {
    for _, scope := range []string{ScopeAuto, ScopeLocalFirst, ScopeCloudFirst, ScopeCloudOnly} {
        if scope == ScopeCloudOnly {
            if err := CheckRoute(Binding{ModelScope: scope}, router.CloudBackend, ""); err != nil {
                t.Fatalf("cloud_only must allow cloud: %v", err)
            }
            if err := CheckRoute(Binding{ModelScope: scope}, router.LocalBackend, ""); err == nil {
                t.Fatal("cloud_only must reject local")
            }
            continue
        }
        for _, backend := range []router.Backend{router.LocalBackend, router.CloudBackend} {
            if err := CheckRoute(Binding{ModelScope: scope}, backend, ""); err != nil {
                t.Fatalf("scope %s backend %s: %v", scope, backend, err)
            }
        }
    }
}

func TestQuotaCountsEveryPath(t *testing.T) {
    b := validBinding()
    b.MaxDailyTokens = 100
    q := NewDailyQuota()
    day := "2026-12-25"
    for i := 0; i < 4; i++ {
        // Each path (subtask, retry, fallback, summary) charges the same
        // binding — the quota is per binding per day, not per request.
        if err := q.Charge(b, day, 25); err != nil {
            t.Fatalf("charge %d: %v", i, err)
        }
    }
    err := q.Charge(b, day, 1)
    if err == nil || !strings.Contains(err.Error(), "max_daily_tokens") {
        t.Fatalf("exhausted quota must fail closed naming max_daily_tokens, got %v", err)
    }
    // Next day resets.
    if err := q.Charge(b, "2026-12-26", 1); err != nil {
        t.Fatalf("next day must reset: %v", err)
    }
    // A different binding has its own bucket.
    other := validBinding()
    other.RunID = "run-2"
    if err := q.Charge(other, day, 1); err != nil {
        t.Fatalf("independent binding bucket: %v", err)
    }
}

func TestQuotaUnlimitedWhenZero(t *testing.T) {
    b := validBinding()
    b.MaxDailyTokens = 0
    q := NewDailyQuota()
    for i := 0; i < 100; i++ {
        if err := q.Charge(b, "2026-12-25", 1000); err != nil {
            t.Fatalf("zero quota means unlimited: %v", err)
        }
    }
}

// TestBindingWireFieldsPinned pins the X-Fusion-Task-Policy wire shape:
// upstream producers (factory-ai dispatch / cowork execution.start) and
// the console mirror emit these exact JSON field names. A rename here
// breaks every producer at once — it must be a coordinated contract
// change, so the golden encoding fails loudly on any field drift.
func TestBindingWireFieldsPinned(t *testing.T) {
    got, err := json.Marshal(validBinding())
    if err != nil {
        t.Fatalf("marshal: %v", err)
    }
    want := `{"tenant_id":"t-1","run_id":"run-1","policy_version":"v2.2.1","model_scope":"local_only","allowed_backends":["local"],"max_daily_tokens":100000,"no_cache":true}`
    if string(got) != want {
        t.Fatalf("binding wire shape drifted — update upstream producers in the same contract change:\n got: %s\nwant: %s", got, want)
    }
    // omitempty on allowed_backends is part of the contract shape.
    b := validBinding()
    b.AllowedBackends = nil
    got, err = json.Marshal(b)
    if err != nil {
        t.Fatalf("marshal: %v", err)
    }
    want = `{"tenant_id":"t-1","run_id":"run-1","policy_version":"v2.2.1","model_scope":"local_only","max_daily_tokens":100000,"no_cache":true}`
    if string(got) != want {
        t.Fatalf("allowed_backends omitempty drifted:\n got: %s\nwant: %s", got, want)
    }
}

func TestParseHeader(t *testing.T) {
    raw := `{"tenant_id":"t-1","run_id":"run-1","policy_version":"v2.2.1","model_scope":"local_only","allowed_backends":["local"],"max_daily_tokens":100000,"no_cache":true}`
    b, err := ParseHeader(raw)
    if err != nil {
        t.Fatalf("parse: %v", err)
    }
    if b.RunID != "run-1" || b.ModelScope != ScopeLocalOnly || !b.NoCache {
        t.Fatalf("roundtrip mismatch: %+v", b)
    }
    if _, err := ParseHeader("not json"); err == nil {
        t.Fatal("garbage header must fail")
    }
    if _, err := ParseHeader(`{"tenant_id":"t-1"}`); err == nil {
        t.Fatal("incomplete policy must fail closed")
    }
}
