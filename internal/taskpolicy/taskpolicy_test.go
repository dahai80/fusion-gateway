package taskpolicy

import (
	"strings"
	"testing"
)

func TestParseHeaderAcceptsValidBinding(t *testing.T) {
	raw := `{"tenant_id":"t-1","run_id":"run-1","policy_version":"v2.2.1","model_scope":"local_only","allowed_backends":["local"],"max_daily_tokens":100000,"no_cache":true}`
	b, err := ParseHeader(raw)
	if err != nil {
		t.Fatalf("valid binding rejected: %v", err)
	}
	if b.RunID != "run-1" || b.ModelScope != ScopeLocalOnly || !b.NoCache || b.MaxDailyTokens != 100000 {
		t.Fatalf("binding decoded wrong: %+v", b)
	}
}

func TestParseHeaderRejectsGarbage(t *testing.T) {
	if _, err := ParseHeader("not json"); err == nil {
		t.Fatal("garbage must not parse")
	}
	if _, err := ParseHeader("{not json"); err == nil {
		t.Fatal("truncated json must not parse")
	}
}

func TestParseHeaderRejectsUnknownFields(t *testing.T) {
	raw := `{"tenant_id":"t","run_id":"r","policy_version":"v2.2.1","model_scope":"explicit","sneaky":"extra"}`
	if _, err := ParseHeader(raw); err == nil {
		t.Fatal("unknown field must fail closed")
	}
}

func TestParseHeaderRejectsMissingIdentity(t *testing.T) {
	raw := `{"policy_version":"v2.2.1","model_scope":"explicit"}`
	if _, err := ParseHeader(raw); err == nil {
		t.Fatal("missing tenant/run must fail closed")
	}
	if _, err := ParseHeader(`{"tenant_id":"t","run_id":"r","model_scope":"explicit"}`); err == nil {
		t.Fatal("missing policy_version must fail closed")
	}
	if _, err := ParseHeader(`{"tenant_id":"t","run_id":"r","policy_version":"v2.2.1","model_scope":"yolo"}`); err == nil {
		t.Fatal("unknown scope must fail closed")
	}
}

func TestCheckRouteLocalOnly(t *testing.T) {
	b := Binding{ModelScope: ScopeLocalOnly}
	if err := CheckRoute(b, "local", ""); err != nil {
		t.Fatalf("local decision under local_only must pass: %v", err)
	}
	err := CheckRoute(b, "cloud", "fusion-mlx")
	if err == nil || !strings.Contains(err.Error(), "local_only") {
		t.Fatalf("cloud decision under local_only must name local_only, got %v", err)
	}
}

func TestCheckRouteExplicit(t *testing.T) {
	b := Binding{ModelScope: ScopeExplicit, AllowedBackends: []string{"cloud"}}
	if err := CheckRoute(b, "cloud", "fusion-mlx"); err != nil {
		t.Fatalf("cloud decision with cloud allowed must pass: %v", err)
	}
	// The bare "cloud" token allows any cloud target; pinning a concrete
	// target requires listing it explicitly.
	b.AllowedBackends = []string{"fusion-mlx"}
	if err := CheckRoute(b, "cloud", "fusion-mlx"); err != nil {
		t.Fatalf("exact cloud target allowlist must pass: %v", err)
	}
	if err := CheckRoute(b, "cloud", "fusion-mlx2"); err == nil {
		t.Fatal("unlisted cloud target must fail for target-pinned allowlist")
	}
	if err := CheckRoute(b, "local", ""); err == nil {
		t.Fatal("local decision under cloud-only allowlist must fail")
	}
}

func TestCheckRouteNoLLM(t *testing.T) {
	b := Binding{ModelScope: ScopeNoLLM}
	if err := CheckRoute(b, "local", ""); err == nil {
		t.Fatal("no_llm must admit no backend")
	}
}

func TestDailyQuotaChargesPerRunAndDay(t *testing.T) {
	q := NewDailyQuota()
	b := Binding{TenantID: "t-1", RunID: "run-q", MaxDailyTokens: 10}
	if err := q.Charge(b, "2026-01-01", 10); err != nil {
		t.Fatalf("charge within quota must pass: %v", err)
	}
	if err := q.Charge(b, "2026-01-01", 1); err == nil || !strings.Contains(err.Error(), "max_daily_tokens") {
		t.Fatalf("exhausted quota must name max_daily_tokens, got %v", err)
	}
	// Next day the ledger resets.
	if err := q.Charge(b, "2026-01-02", 10); err != nil {
		t.Fatalf("new day must reset the ledger: %v", err)
	}
	// A different run charges independently.
	other := Binding{TenantID: "t-1", RunID: "run-other", MaxDailyTokens: 10}
	if err := q.Charge(other, "2026-01-02", 5); err != nil {
		t.Fatalf("other runs charge independently: %v", err)
	}
}
