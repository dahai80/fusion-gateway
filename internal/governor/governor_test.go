package governor

// #952: MemoryGovernor four-tier hysteresis state machine. The state
// machine is pure (injectable clock + metrics) so every hysteresis rule
// is pinned by a test; the Run loop only wires sampling + side effects.

import (
    "testing"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/hardware"
)

func testCfg() *config.GovernorConfig {
    return &config.GovernorConfig{
        Enabled:             true,
        SampleIntervalMS:    500,
        MemoryRatioL1:       0.72,
        MemoryRatioL2:       0.82,
        MemoryRatioL3:       0.90,
        SwapUsedBytesL2:     2 * 1024 * 1024 * 1024,
        SwapRateBytesL3:     256 * 1024 * 1024,
        DowngradeDebounceMS: 15000,
    }
}

func fakeClock() (*clock, func(time.Duration)) {
    c := &clock{now: time.Date(2026, 12, 28, 8, 0, 0, 0, time.UTC)}
    return c, func(d time.Duration) { c.now = c.now.Add(d) }
}

func Test952_UpgradeNeedsTwoConsecutiveTicks(t *testing.T) {
    cfg := testCfg()
    c, _ := fakeClock()
    g := New(cfg, nil, nil, c.Now, func() int { return 0 })

    m := hardware.HardwareMetrics{MemoryUsedRatio: 0.75} // above L1 only
    if tier, _ := g.evaluate(c.Now(), m); tier != TierL0 {
        t.Fatalf("first L1 tick must stay L0, got %v", tier)
    }
    if tier, _ := g.evaluate(c.Now(), m); tier != TierL1 {
        t.Fatalf("second L1 tick must upgrade to L1, got %v", tier)
    }
}

func Test952_SingleTickThenCalmStaysL0(t *testing.T) {
    cfg := testCfg()
    c, _ := fakeClock()
    g := New(cfg, nil, nil, c.Now, func() int { return 0 })

    hot := hardware.HardwareMetrics{MemoryUsedRatio: 0.75}
    g.evaluate(c.Now(), hot)
    g.evaluate(c.Now(), hardware.HardwareMetrics{MemoryUsedRatio: 0.5}) // candidate L0
    if g.Tier() != TierL0 {
        t.Fatalf("single hot tick then calm must stay L0, got %v", g.Tier())
    }
}

func Test952_L3FiresImmediately(t *testing.T) {
    cfg := testCfg()
    c, _ := fakeClock()
    g := New(cfg, nil, nil, c.Now, func() int { return 0 })

    m := hardware.HardwareMetrics{MemoryUsedRatio: 0.91}
    tier, changed := g.evaluate(c.Now(), m)
    if tier != TierL3 || !changed {
        t.Fatalf("L3 trigger must fire immediately, got %v changed=%v", tier, changed)
    }
}

func Test952_SwapRateL3Trigger(t *testing.T) {
    cfg := testCfg()
    c, _ := fakeClock()
    g := New(cfg, nil, nil, c.Now, func() int { return 0 })

    // 16KB pages: 20000 pages/s = ~327MB/s > 256MB/s threshold.
    m := hardware.HardwareMetrics{SwapPageInRate: 12000, SwapPageOutRate: 8000}
    if tier, _ := g.evaluate(c.Now(), m); tier != TierL3 {
        t.Fatalf("swap rate above L3 line must fire immediately, got %v", tier)
    }
}

func Test952_DowngradeNeedsSustainedCalm(t *testing.T) {
    cfg := testCfg()
    c, advance := fakeClock()
    g := New(cfg, nil, nil, c.Now, func() int { return 0 })

    hot := hardware.HardwareMetrics{MemoryUsedRatio: 0.91}
    g.evaluate(c.Now(), hot)
    if g.Tier() != TierL3 {
        t.Fatalf("setup: L3 expected")
    }
    calm := hardware.HardwareMetrics{MemoryUsedRatio: 0.5}
    // Ticks every 500ms for 14.5s: still L3 (below debounce).
    for i := 0; i < 29; i++ {
        advance(500 * time.Millisecond)
        tier, _ := g.evaluate(c.Now(), calm)
        if tier != TierL3 {
            t.Fatalf("downgrade before debounce must hold L3, got %v at tick %d", tier, i)
        }
    }
    advance(500 * time.Millisecond)
    tier, changed := g.evaluate(c.Now(), calm)
    if tier != TierL0 || !changed {
        t.Fatalf("sustained calm must downgrade to L0, got %v changed=%v", tier, changed)
    }
}

func Test952_IntermediateCalmResetsDebounce(t *testing.T) {
    cfg := testCfg()
    c, advance := fakeClock()
    g := New(cfg, nil, nil, c.Now, func() int { return 0 })

    hot := hardware.HardwareMetrics{MemoryUsedRatio: 0.91}
    g.evaluate(c.Now(), hot)
    calm := hardware.HardwareMetrics{MemoryUsedRatio: 0.5}
    spike := hardware.HardwareMetrics{MemoryUsedRatio: 0.75} // candidate L1, still below L3
    for i := 0; i < 20; i++ {
        advance(500 * time.Millisecond)
        g.evaluate(c.Now(), calm)
    }
    g.evaluate(c.Now(), spike) // debounce target moves to L1 clock restart? candidate is L1: reset calm streak
    for i := 0; i < 29; i++ {
        advance(500 * time.Millisecond)
        g.evaluate(c.Now(), calm)
    }
    if g.Tier() != TierL3 {
        t.Fatalf("intermediate tick must reset the downgrade streak, still L3, got %v", g.Tier())
    }
    advance(500 * time.Millisecond)
    if tier, _ := g.evaluate(c.Now(), calm); tier != TierL0 {
        t.Fatalf("streak complete must downgrade, got %v", tier)
    }
}

func Test952_UnloadActionsFireOncePerTierEntry(t *testing.T) {
    cfg := testCfg()
    cfg.UnloadModelSL2 = []string{"planner-vision"}
    cfg.UnloadModelSL3 = []string{"grounding-960"}
    c, advance := fakeClock()
    u := &fakeUnloader{}
    g := New(cfg, nil, u, c.Now, func() int { return 0 })

    l2 := hardware.HardwareMetrics{MemoryUsedRatio: 0.85}
    g.handleTick(l2)
    g.handleTick(l2) // upgrade to L2 -> unload l2 models
    if got := u.calls["planner-vision"]; got != 1 {
        t.Fatalf("L2 entry must unload planner once, got %d", got)
    }

    l3 := hardware.HardwareMetrics{MemoryUsedRatio: 0.91}
    g.handleTick(l3) // immediate L3 -> unload l3 models
    if got := u.calls["grounding-960"]; got != 1 {
        t.Fatalf("L3 entry must unload grounding once, got %d", got)
    }

    // L2 unload must NOT re-fire while staying at L3.
    g.handleTick(l3)
    g.handleTick(l3)
    if got := u.calls["planner-vision"]; got != 1 {
        t.Fatalf("L2 unload must fire exactly once per entry, got %d", got)
    }
    // Downgrade + re-upgrade fires again.
    for i := 0; i < 31; i++ {
        advance(500 * time.Millisecond)
        g.evaluate(c.Now(), hardware.HardwareMetrics{MemoryUsedRatio: 0.5})
    }
    g.handleTick(l2)
    g.handleTick(l2)
    if got := u.calls["planner-vision"]; got != 2 {
        t.Fatalf("re-entry into L2 must unload again, got %d", got)
    }
}

func Test952_MLXPressureLevelMapsToTiers(t *testing.T) {
    cfg := testCfg()
    c, _ := fakeClock()
    g := New(cfg, nil, nil, c.Now, func() int { return 0 })

    // Engine critical (2) is an L2 candidate: 2 ticks upgrade.
    crit := hardware.HardwareMetrics{MLXMemoryPressureLevel: 2}
    g.evaluate(c.Now(), crit)
    if tier, _ := g.evaluate(c.Now(), crit); tier != TierL2 {
        t.Fatalf("engine critical pressure must drive L2, got %v", tier)
    }

    // Elevated (1) is an L1 candidate only.
    c2, _ := fakeClock()
    g2 := New(cfg, nil, nil, c2.Now, func() int { return 0 })
    elev := hardware.HardwareMetrics{MLXMemoryPressureLevel: 1}
    g2.evaluate(c2.Now(), elev)
    if tier, _ := g2.evaluate(c2.Now(), elev); tier != TierL1 {
        t.Fatalf("engine elevated pressure must drive L1, got %v", tier)
    }
}

type clock struct{ now time.Time }

func (c *clock) Now() time.Time { return c.now }

type fakeUnloader struct{ calls map[string]int }

func (f *fakeUnloader) UnloadModel(model string) error {
    if f.calls == nil {
        f.calls = map[string]int{}
    }
    f.calls[model]++
    return nil
}
