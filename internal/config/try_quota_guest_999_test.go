package config

import "testing"

// #999: guest metering + per-sub budget config parses and survives validate.
func TestTryQuotaGuestFieldsParse(t *testing.T) {
    cfg := DefaultConfig()
    cfg.TryQuota.Enabled = true
    cfg.TryQuota.GuestSecret = "site-shared-secret"
    cfg.TryQuota.GuestBudget = 10000
    cfg.TryQuota.SubBudgets = map[string]int{"user-a": 200000, "anon:special": 50000}

    if err := validate(&cfg); err != nil {
        t.Fatalf("validate failed: %v", err)
    }
    if cfg.TryQuota.GuestSecret == "" || cfg.TryQuota.GuestBudget != 10000 {
        t.Fatalf("guest fields lost: %+v", cfg.TryQuota)
    }
    if cfg.TryQuota.SubBudgets["user-a"] != 200000 {
        t.Fatalf("sub_budgets lost: %+v", cfg.TryQuota.SubBudgets)
    }
}
