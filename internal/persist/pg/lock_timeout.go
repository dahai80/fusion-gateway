package pg

import (
    "log/slog"

    "github.com/jackc/pgx/v5/pgxpool"
)

// defaultLockTimeoutMS bounds how long any statement on a persist pool waits
// for a table lock. A stuck local pg_dump holding ACCESS SHARE used to wedge
// schema provision (ALTER TABLE needs ACCESS EXCLUSIVE) until the startup
// deadline expired, turning supervisor auto-restart into a fatal crashloop
// (gateway#792, 2026-12-07 incident). A few seconds of lock wait is enough:
// the provision call fails fast with an actionable error and the next
// auto-restart retry succeeds once the blocker exits.
const defaultLockTimeoutMS = "5000"

// ApplyLockTimeout sets lock_timeout as a runtime parameter on every
// connection the pool will open. Call it right after pgxpool.ParseConfig,
// before NewWithConfig. Statement execution (COPY/INSERT) is unaffected —
// they do not contend for heavy locks; only DDL and lock-takers do.
func ApplyLockTimeout(poolCfg *pgxpool.Config) {
    if poolCfg == nil || poolCfg.ConnConfig == nil {
        return
    }
    poolCfg.ConnConfig.RuntimeParams["lock_timeout"] = defaultLockTimeoutMS
    slog.Info("pg persist lock_timeout applied", "lock_timeout_ms", defaultLockTimeoutMS)
}
