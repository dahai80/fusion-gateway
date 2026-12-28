package governor

import (
    "context"
    "errors"
    "testing"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
)

type clockLan struct {
    now time.Time
}

func (c *clockLan) Now() time.Time { return c.now }

func (c *clockLan) Advance(d time.Duration) { c.now = c.now.Add(d) }

func lanProbeErr(msg string) func(context.Context) LanProbeResult {
    return func(context.Context) LanProbeResult {
        return LanProbeResult{Err: errors.New(msg)}
    }
}

func lanProbeOK(queue int, kv float64) func(context.Context) LanProbeResult {
    return func(context.Context) LanProbeResult {
        return LanProbeResult{QueueReqs: queue, KVCacheUsage: kv}
    }
}

func newTestLan(cfg config.LanGPUConfig, now func() time.Time, probe func(context.Context) LanProbeResult) *LanCircuitBreaker {
    return NewLanCircuitBreaker(&cfg, now, probe)
}

func testLanCfg() config.LanGPUConfig {
    return config.LanGPUConfig{
        MaxQueueReqs:      6,
        MaxKVCacheUsage:   0.94,
        ProbeIntervalMS:   2000,
        OpenCooldownMS:    15000,
        MaxBackoffMS:      180000,
    }
}

func Test952_LanBreakerOpensAfterThreeFailures(t *testing.T) {
    clk := &clockLan{now: time.Now()}
    b := newTestLan(testLanCfg(), clk.Now, lanProbeErr("conn refused"))
    if !b.Allowed() {
        t.Fatalf("expected allowed in closed state")
    }
    b.ProbeTick(context.Background())
    b.ProbeTick(context.Background())
    if !b.Allowed() {
        t.Fatalf("expected allowed after 2 failures")
    }
    b.ProbeTick(context.Background())
    if b.Allowed() {
        t.Fatalf("expected blocked after 3 consecutive failures")
    }
    if st := b.State(); st != LanOpen {
        t.Fatalf("state = %v, want LanOpen", st)
    }
}

func Test952_LanBreakerHealthyProbeResetsStreak(t *testing.T) {
    clk := &clockLan{now: time.Now()}
    b := newTestLan(testLanCfg(), clk.Now, lanProbeErr("down"))
    b.ProbeTick(context.Background())
    b.ProbeTick(context.Background())
    b.probe = lanProbeOK(1, 0.3)
    b.ProbeTick(context.Background())
    b.probe = lanProbeErr("down")
    b.ProbeTick(context.Background())
    b.ProbeTick(context.Background())
    if b.Allowed() != true {
        t.Fatalf("streak should reset on healthy probe; got blocked")
    }
}

func Test952_LanBreakerHalfOpenAfterCooldown(t *testing.T) {
    clk := &clockLan{now: time.Now()}
    b := newTestLan(testLanCfg(), clk.Now, lanProbeErr("down"))
    for i := 0; i < 3; i++ {
        b.ProbeTick(context.Background())
    }
    if b.State() != LanOpen {
        t.Fatalf("precondition: want LanOpen")
    }
    clk.Advance(15 * time.Second)
    if !b.Allowed() {
        t.Fatalf("cooldown expired: canary traffic should be allowed (half-open)")
    }
    if st := b.State(); st != LanHalfOpen {
        t.Fatalf("state = %v, want LanHalfOpen", st)
    }
}

func Test952_LanBreakerClosesAfterTwoSuccesses(t *testing.T) {
    clk := &clockLan{now: time.Now()}
    b := newTestLan(testLanCfg(), clk.Now, lanProbeErr("down"))
    for i := 0; i < 3; i++ {
        b.ProbeTick(context.Background())
    }
    clk.Advance(15 * time.Second)
    b.Allowed() // half-open transition
    b.probe = lanProbeOK(0, 0.2)
    b.RecordSuccess()
    if b.State() != LanHalfOpen {
        t.Fatalf("one success is not enough to close")
    }
    b.RecordSuccess()
    if st := b.State(); st != LanClosed {
        t.Fatalf("state = %v, want LanClosed after 2 successes", st)
    }
    if !b.Allowed() {
        t.Fatalf("closed state must allow traffic")
    }
}

func Test952_LanBreakerHalfOpenFailureReopensWithBackoff(t *testing.T) {
    clk := &clockLan{now: time.Now()}
    b := newTestLan(testLanCfg(), clk.Now, lanProbeErr("down"))
    for i := 0; i < 3; i++ {
        b.ProbeTick(context.Background())
    }
    clk.Advance(15 * time.Second)
    b.Allowed()
    b.RecordFailure()
    if b.State() != LanOpen {
        t.Fatalf("failure in half-open must reopen")
    }
    // Backoff doubled: 30s now.
    clk.Advance(15 * time.Second)
    if b.Allowed() {
        t.Fatalf("backoff cooldown (30s) not elapsed yet")
    }
    clk.Advance(15 * time.Second)
    if !b.Allowed() {
        t.Fatalf("doubled cooldown should have expired")
    }
}

func Test952_LanBreakerBackoffCapped(t *testing.T) {
    clk := &clockLan{now: time.Now()}
    b := newTestLan(testLanCfg(), clk.Now, lanProbeErr("down"))
    // Cycle open/half-open-fail repeatedly; cooldown must never exceed 180s.
    for cycle := 0; cycle < 6; cycle++ {
        for b.Allowed() == false {
            clk.Advance(60 * time.Second)
        }
        if got := b.currentCooldown(); got > 180000*time.Millisecond {
            t.Fatalf("cycle %d cooldown %v exceeds cap", cycle, got)
        }
        b.RecordFailure()
    }
}

func Test952_LanBreakerQueueAndKVThresholdsUnhealthy(t *testing.T) {
    clk := &clockLan{now: time.Now()}
    cfg := testLanCfg()
    b := newTestLan(cfg, clk.Now, lanProbeOK(10, 0.5))
    b.ProbeTick(context.Background())
    b.ProbeTick(context.Background())
    b.ProbeTick(context.Background())
    if b.State() != LanOpen {
        t.Fatalf("queue 10 > max 6 must count as unhealthy")
    }
    b2 := newTestLan(cfg, clk.Now, lanProbeOK(1, 0.99))
    b2.ProbeTick(context.Background())
    b2.ProbeTick(context.Background())
    b2.ProbeTick(context.Background())
    if b2.State() != LanOpen {
        t.Fatalf("kv usage 0.99 > 0.94 must count as unhealthy")
    }
}
