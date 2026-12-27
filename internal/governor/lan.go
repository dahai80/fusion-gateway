package governor

import (
    "context"
    "log/slog"
    "sync"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
)

// LanState (#952): LAN GPU offload circuit breaker state.
type LanState int

const (
    LanClosed LanState = iota
    LanHalfOpen
    LanOpen
)

func (s LanState) String() string {
    switch s {
    case LanClosed:
        return "closed"
    case LanHalfOpen:
        return "half_open"
    default:
        return "open"
    }
}

// LanProbeResult (#952): one probe observation from the remote node.
type LanProbeResult struct {
    QueueReqs    int
    KVCacheUsage float64
    Err          error
}

// LanCircuitBreaker (#952): health gate for the LAN GPU offload target.
// CLOSED admits traffic while consecutive probe failures < 3; three
// consecutive unhealthy probes open the circuit for openCooldown (doubling
// per re-open, capped at maxBackoff). After the cooldown the breaker goes
// HALF_OPEN: canary traffic is admitted, and 2 consecutive successes close
// it again; any failure re-opens with the doubled cooldown.
type LanCircuitBreaker struct {
    mu    sync.Mutex
    cfg   config.LanGPUConfig
    now   func() time.Time
    probe func(context.Context) LanProbeResult

    state          LanState
    consecFails    int
    consecSuccess  int
    openUntil      time.Time
    halfOpenSince  time.Time
    reopens        int
}

// unhealthy decides whether one probe observation counts as a failure.
func (b *LanCircuitBreaker) unhealthy(r LanProbeResult) bool {
    if r.Err != nil {
        return true
    }
    if b.cfg.MaxQueueReqs > 0 && r.QueueReqs > b.cfg.MaxQueueReqs {
        return true
    }
    if b.cfg.MaxKVCacheUsage > 0 && r.KVCacheUsage > b.cfg.MaxKVCacheUsage {
        return true
    }
    return false
}

func (b *LanCircuitBreaker) cooldown() time.Duration {
    base := time.Duration(b.cfg.OpenCooldownMS) * time.Millisecond
    backoff := base << uint(min(b.reopens, 20))
    capD := time.Duration(b.cfg.MaxBackoffMS) * time.Millisecond
    if capD > 0 && backoff > capD {
        return capD
    }
    if backoff < base {
        return base
    }
    return backoff
}

// currentCooldown exposes the active cooldown for tests/metrics.
func (b *LanCircuitBreaker) currentCooldown() time.Duration {
    b.mu.Lock()
    defer b.mu.Unlock()
    return b.cooldown()
}

// NewLanCircuitBreaker builds the breaker. now and probe are injectable for
// tests; pass nil now for wall clock.
func NewLanCircuitBreaker(cfg *config.LanGPUConfig, now func() time.Time, probe func(context.Context) LanProbeResult) *LanCircuitBreaker {
    b := &LanCircuitBreaker{cfg: *cfg, probe: probe, state: LanClosed}
    if now != nil {
        b.now = now
    } else {
        b.now = time.Now
    }
    return b
}

// State returns the current breaker state.
func (b *LanCircuitBreaker) State() LanState {
    b.mu.Lock()
    defer b.mu.Unlock()
    return b.state
}

// Allowed reports whether offload traffic may go to the LAN node right now.
// Transitioning out of OPEN after cooldown lazily flips to HALF_OPEN and
// admits canary traffic for canaryMS.
func (b *LanCircuitBreaker) Allowed() bool {
    b.mu.Lock()
    defer b.mu.Unlock()
    now := b.now()
    switch b.state {
    case LanClosed:
        return true
    case LanOpen:
        if now.Before(b.openUntil) {
            return false
        }
        b.state = LanHalfOpen
        b.halfOpenSince = now
        b.consecSuccess = 0
        slog.Info("lan_gpu breaker half-open; admitting canary traffic",
            "reopens", b.reopens, "cooldown_ms", b.cooldown().Milliseconds())
        return true
    default: // LanHalfOpen
        canary := time.Duration(b.cfg.CanaryMS) * time.Millisecond
        if canary > 0 && now.Sub(b.halfOpenSince) > canary {
            // Canary window elapsed without closing: re-open to retry later.
            b.openUntil = now.Add(b.cooldown())
            b.state = LanOpen
            slog.Info("lan_gpu breaker canary window elapsed without closing; re-opened",
                "reopens", b.reopens)
            return false
        }
        return true
    }
}

// RecordSuccess registers a real (or canary) success. In HALF_OPEN two
// consecutive successes close the breaker and reset backoff.
func (b *LanCircuitBreaker) RecordSuccess() {
    b.mu.Lock()
    defer b.mu.Unlock()
    b.consecFails = 0
    if b.state == LanHalfOpen {
        b.consecSuccess++
        if b.consecSuccess >= 2 {
            b.state = LanClosed
            b.reopens = 0
            b.consecSuccess = 0
            slog.Info("lan_gpu breaker closed after successful canary",
                "reopens_reset", true)
        }
    }
}

// RecordFailure registers a real (or canary) failure. In HALF_OPEN any
// failure re-opens with doubled backoff; in CLOSED it counts toward the
// 3-strike threshold only via ProbeTick, but a real-traffic failure is
// signal too and increments the streak.
func (b *LanCircuitBreaker) RecordFailure() {
    b.mu.Lock()
    defer b.mu.Unlock()
    b.consecSuccess = 0
    switch b.state {
    case LanHalfOpen:
        b.openUntil = b.now().Add(b.cooldown())
        b.reopens++
        b.state = LanOpen
        slog.Warn("lan_gpu breaker re-opened after canary failure",
            "reopens", b.reopens, "cooldown_ms", b.cooldown().Milliseconds())
    case LanClosed:
        b.consecFails++
        if b.consecFails >= 3 {
            b.openUntil = b.now().Add(b.cooldown())
            b.reopens++
            b.state = LanOpen
            slog.Warn("lan_gpu breaker opened after 3 consecutive failures",
                "reopens", b.reopens, "cooldown_ms", b.cooldown().Milliseconds())
        }
    }
}

// ProbeTick runs one probe cycle: records the observation against the
// streak. Called by the background worker at probe_interval_ms.
func (b *LanCircuitBreaker) ProbeTick(ctx context.Context) {
    b.mu.Lock()
    probe := b.probe
    b.mu.Unlock()
    if probe == nil {
        return
    }
    r := probe(ctx)
    b.mu.Lock()
    defer b.mu.Unlock()
    if b.unhealthy(r) {
        b.consecSuccess = 0
        if b.state == LanClosed {
            b.consecFails++
            if b.consecFails >= 3 {
                b.openUntil = b.now().Add(b.cooldown())
                b.reopens++
                b.state = LanOpen
                slog.Warn("lan_gpu breaker opened: probe unhealthy 3x",
                    "err", r.Err, "queue", r.QueueReqs, "kv", r.KVCacheUsage,
                    "cooldown_ms", b.cooldown().Milliseconds())
            }
        }
        return
    }
    b.consecFails = 0
    if b.state == LanHalfOpen {
        b.consecSuccess++
        if b.consecSuccess >= 2 {
            b.state = LanClosed
            b.reopens = 0
            b.consecSuccess = 0
            slog.Info("lan_gpu breaker closed: probe healthy 2x in half-open")
        }
    }
}
