package pg

import (
    "testing"

    "github.com/jackc/pgx/v5/pgxpool"
)

// gateway#792: persist pools must carry lock_timeout so a stuck pg_dump
// holding ACCESS SHARE fails schema provision fast (seconds) instead of
// wedging until the startup deadline and crashlooping the gateway.
func TestApplyLockTimeout(t *testing.T) {
    poolCfg, err := pgxpool.ParseConfig("postgres://user:pass@127.0.0.1:5432/db")
    if err != nil {
        t.Fatalf("parse config: %v", err)
    }
    ApplyLockTimeout(poolCfg)
    got := poolCfg.ConnConfig.RuntimeParams["lock_timeout"]
    if got != defaultLockTimeoutMS {
        t.Fatalf("lock_timeout = %q, want %q", got, defaultLockTimeoutMS)
    }
}

func TestApplyLockTimeoutNilSafe(t *testing.T) {
    ApplyLockTimeout(nil)
    ApplyLockTimeout(&pgxpool.Config{})
}
