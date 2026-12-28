// Package governor implements the MemoryGovernor (#952, osagent-optim-1226
// §6.3): a 500ms four-tier hysteresis state machine over memory pressure.
// Gateway stays non-invasive: the governor observes hardware + engine
// gauges, publishes the tier, and issues opt-in model-unload calls to the
// local fusion-mlx admin API on tier entry — it never mutates engine
// internals directly.
//
// Hysteresis (per the issue):
//   - upgrade: 2 consecutive sample ticks above the tier line, or an L3
//     trigger (memory >= l3, swap rate >= threshold, or kernel pressure
//     level 4) which fires immediately
//   - downgrade: the lower candidate must hold for downgrade_debounce_ms
//     (default 15s); a different candidate restarts the streak
package governor

import (
    "context"
    "log/slog"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/hardware"
)

// Tier is the MemoryGovernor level (L0 GREEN .. L3 RED).
type Tier int

const (
    TierL0 Tier = 0
    TierL1 Tier = 1
    TierL2 Tier = 2
    TierL3 Tier = 3
)

func (t Tier) String() string {
    switch t {
    case TierL1:
        return "L1"
    case TierL2:
        return "L2"
    case TierL3:
        return "L3"
    default:
        return "L0"
    }
}

// Unloader removes one loaded model from the local engine (opt-in side
// effect; nil = observe only).
type Unloader interface {
    UnloadModel(model string) error
}

// pressureProbe returns the macOS kernel memory-pressure level
// (kern.memorystatus_vm_pressure_level, 1-4) or 0 when unavailable
// (non-darwin, sysctl failure — "no opinion").
type pressureProbe func() int

// Governor holds the tier state machine. All mutable state is guarded by
// mu; evaluate runs on the sampler goroutine only.
type Governor struct {
    cfg        *config.GovernorConfig
    hw         *hardware.Collector
    unloader   Unloader
    probe      pressureProbe
    now        func() time.Time
    sampleMS   int

    mu   chan struct{}
    tier Tier

    // Upgrade tracking: candidate tier + consecutive ticks at it.
    pendingUp   Tier
    upStreak    int
    // Downgrade tracking: candidate tier + sustained elapsed.
    pendingDown   Tier
    downElapsedMS int
    hasPendingDown bool
}

// New builds the governor. hw may be nil (metrics-only tests); unloader
// may be nil (observe only); now is injectable for tests.
func New(cfg *config.GovernorConfig, hw *hardware.Collector, unloader Unloader,
    now func() time.Time, probe pressureProbe) *Governor {
    if now == nil {
        now = time.Now
    }
    if probe == nil {
        probe = kernelPressureLevel
    }
    if cfg.SampleIntervalMS <= 0 {
        cfg.SampleIntervalMS = 500
    }
    return &Governor{
        cfg:      cfg,
        hw:       hw,
        unloader: unloader,
        probe:    probe,
        now:      now,
        sampleMS: cfg.SampleIntervalMS,
        mu:       make(chan struct{}, 1),
    }
}

// Tier returns the current level.
func (g *Governor) Tier() Tier {
    g.mu <- struct{}{}
    t := g.tier
    <-g.mu
    return t
}

func (g *Governor) setTier(t Tier) {
    g.mu <- struct{}{}
    g.tier = t
    <-g.mu
}

func (g *Governor) lock()  { g.mu <- struct{}{} }
func (g *Governor) unlock() { <-g.mu }

// candidateFor derives the tier the current sample warrants (ignoring
// hysteresis).
func (g *Governor) candidateFor(m hardware.HardwareMetrics) Tier {
    c := g.cfg
    // L3 triggers: immediate by design.
    if m.MemoryUsedRatio >= c.MemoryRatioL3 {
        return TierL3
    }
    if c.SwapRateBytesL3 > 0 && g.swapRateBytes(m) >= c.SwapRateBytesL3 {
        return TierL3
    }
    if g.probe() >= 4 {
        return TierL3
    }
    // L2 triggers.
    if m.MemoryUsedRatio >= c.MemoryRatioL2 {
        return TierL2
    }
    if c.SwapUsedBytesL2 > 0 && m.SwapUsed >= c.SwapUsedBytesL2 {
        return TierL2
    }
    if m.MLXMemoryPressureLevel >= 2 {
        return TierL2
    }
    // L1 triggers.
    if m.MemoryUsedRatio >= c.MemoryRatioL1 {
        return TierL1
    }
    if m.MLXMemoryPressureLevel == 1 {
        return TierL1
    }
    return TierL0
}

// swapRateBytes converts pages/s (16KB pages) to bytes/s.
func (g *Governor) swapRateBytes(m hardware.HardwareMetrics) float64 {
    const pageSize = 16 * 1024
    return float64(m.SwapPageInRate+m.SwapPageOutRate) * pageSize
}

// evaluate runs one hysteresis tick and returns (tier, changed). The
// caller owns side effects on changed.
func (g *Governor) evaluate(now time.Time, m hardware.HardwareMetrics) (Tier, bool) {
    g.lock()
    defer g.unlock()
    cand := g.candidateFor(m)

    if cand > g.tier {
        if cand == TierL3 {
            g.tier = TierL3
            g.pendingDown, g.downElapsedMS, g.hasPendingDown = TierL0, 0, false
            g.pendingUp, g.upStreak = TierL0, 0
            return g.tier, true
        }
        if g.pendingUp == cand {
            g.upStreak++
        } else {
            g.pendingUp = cand
            g.upStreak = 1
        }
        if g.upStreak >= 2 {
            g.tier = cand
            g.pendingUp, g.upStreak = TierL0, 0
            g.pendingDown, g.downElapsedMS, g.hasPendingDown = TierL0, 0, false
            return g.tier, true
        }
        return g.tier, false
    }

    if cand < g.tier {
        if g.hasPendingDown && g.pendingDown == cand {
            g.downElapsedMS += g.sampleMS
        } else {
            // First tick of a new downgrade candidate already holds one
            // full sample interval of calm.
            g.pendingDown = cand
            g.downElapsedMS = g.sampleMS
            g.hasPendingDown = true
        }
        if g.downElapsedMS >= g.cfg.DowngradeDebounceMS {
            g.tier = g.pendingDown
            g.pendingDown, g.downElapsedMS, g.hasPendingDown = TierL0, 0, false
            return g.tier, true
        }
        return g.tier, false
    }

    // cand == tier: clear pending downgrade (sustained calm achieved) and
    // any upgrade streak.
    g.hasPendingDown = false
    g.pendingUp, g.upStreak = TierL0, 0
    return g.tier, false
}

// handleTick is one sampled hysteresis tick: evaluate, publish the gauge,
// and fire unload actions on tier entry. Used by Run and directly by tests.
func (g *Governor) handleTick(m hardware.HardwareMetrics) (Tier, bool) {
    tier, changed := g.evaluate(g.now(), m)
    observabilitySetTier(int(tier))
    if changed {
        slog.Info("governor tier changed", "tier", tier.String())
        g.applyActions(tier)
    }
    return tier, changed
}

// Run samples every SampleIntervalMS until ctx is done, applying the
// hysteresis and firing unload actions on tier entry. Intended to run as
// a lifecycle worker.
func (g *Governor) Run(ctx context.Context) {
    ticker := time.NewTicker(time.Duration(g.sampleMS) * time.Millisecond)
    defer ticker.Stop()
    for {
        select {
        case <-ctx.Done():
            return
        case <-ticker.C:
            m := hardware.HardwareMetrics{}
            if g.hw != nil {
                m = g.hw.Latest()
            }
            g.handleTick(m)
        }
    }
}

// applyActions fires the unload list for the entered tier (L2 and L3;
// downgrades unload nothing — reload is the engine's lazy path).
func (g *Governor) applyActions(tier Tier) {
    if g.unloader == nil {
        return
    }
    var models []string
    switch tier {
    case TierL2:
        models = g.cfg.UnloadModelSL2
    case TierL3:
        models = g.cfg.UnloadModelSL3
    default:
        return
    }
    for _, model := range models {
        if err := g.unloader.UnloadModel(model); err != nil {
            slog.Error("governor unload failed", "tier", tier.String(), "model", model, "error", err)
        } else {
            slog.Info("governor unloaded model", "tier", tier.String(), "model", model)
        }
    }
}
