package config

// CorrelationConfig is the correlation.* namespace (#755, flywheel
// correlation layer per fusion#17): opt-in logging of LLM transport-side
// request metadata (model, route, latency, token counts, status) keyed by a
// correlation id for the mining-job consumers. Default OFF — with
// correlation.enabled=false no store is built, no header is echoed, no row
// is written, and gateway behavior is byte-identical to before.
//
// Privacy contract: records carry metadata only. There is no prompt or
// completion body field anywhere in the schema (enforced by test) — content
// retention stays on the separately gated capture plane. Redaction is
// structural: nothing sensitive ever enters a record, so the admin read API
// needs no additional scrubbing before export.
type CorrelationConfig struct {
    Enabled bool `mapstructure:"enabled"`
    // RetentionDays bounds how long rows live; the purge worker deletes
    // anything older. Default 30.
    RetentionDays int `mapstructure:"retention_days"`
    // MaxMemoryRecords bounds the in-memory fallback store used when no PG
    // DSN is configured. Default 10000.
    MaxMemoryRecords int `mapstructure:"max_memory_records"`
    // TrustedTaskKeys (#790) lists API key names allowed to pass task-context
    // headers (X-Fusion-Work-Item / X-Fusion-Attempt-Id / X-Fusion-Arm /
    // X-Fusion-Idempotency-Key). The master key is always trusted. Task
    // context from any other credential is ignored — tenant identity comes
    // from authentication, never from bare request headers (plan §2).
    TrustedTaskKeys []string `mapstructure:"trusted_task_keys"`
}

// defaultCorrelationConfig seeds the values a minimal config.yaml omits.
func defaultCorrelationConfig() CorrelationConfig {
    return CorrelationConfig{
        Enabled:          false,
        RetentionDays:    30,
        MaxMemoryRecords: 10000,
    }
}

// validateCorrelation repairs degenerate tuning values in place (same
// contract as persistence/ops: knobs, not correctness).
func validateCorrelation(cfg *Config) error {
    c := &cfg.Correlation
    if c.RetentionDays <= 0 {
        c.RetentionDays = 30
    }
    if c.MaxMemoryRecords <= 0 {
        c.MaxMemoryRecords = 10000
    }
    return nil
}
