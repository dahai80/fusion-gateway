package config

import "testing"

// #755: correlation knobs repair-in-place; disabled stays the zero default.
func TestValidateCorrelation(t *testing.T) {
    cfg := DefaultConfig()
    if cfg.Correlation.Enabled {
        t.Fatalf("correlation must default off")
    }
    if cfg.Correlation.RetentionDays != 30 || cfg.Correlation.MaxMemoryRecords != 10000 {
        t.Fatalf("defaults wrong: %+v", cfg.Correlation)
    }
    cfg.Correlation.RetentionDays = -5
    cfg.Correlation.MaxMemoryRecords = 0
    if err := validateCorrelation(&cfg); err != nil {
        t.Fatalf("validate: %v", err)
    }
    if cfg.Correlation.RetentionDays != 30 || cfg.Correlation.MaxMemoryRecords != 10000 {
        t.Fatalf("repair-in-place failed: %+v", cfg.Correlation)
    }
}
