package shell

import (
    "log/slog"
    "math"
    "sync"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
)

// AdaptiveLimit (#908) is the deterministic per-upstream concurrency gauge
// for the shell proxy plane, following the Gradient2 lineage (Netflix
// concurrency-limits): concurrency limits are measured from latency, not
// configured. A short-window and a long-window EWMA of upstream RTT form a
// queueing-trend signal — when the fast average outruns the slow one, the
// limit shrinks multiplicatively; when latency flatlines, the limit grows
// back additively. Requests beyond the current limit are rejected with a
// Retry-After instead of queueing onto a saturated upstream.
//
// Contract: single mutex, no randomness — the same request/RTT sequence
// yields the same limit trajectory. Disabled by default (config-gated);
// when disabled Acquire always succeeds and no state is recorded.

const (
    adaptiveFastAlpha   = 0.3
    adaptiveSlowAlpha   = 0.1
    adaptiveMinGradient = 0.5
    adaptiveRetryAfter  = time.Second
    // Queueing trend counts only when the fast EWMA exceeds the slow one by
    // more than this headroom — EWMA pairs converge asymptotically, so an
    // exact comparison would keep "shrinking" by epsilon forever.
    adaptiveQueueHeadroom = 1.02
)

type adaptiveState struct {
    inflight int
    limit    float64
    short    float64
    long     float64
    seeded   bool
}

// AdaptiveLimit tracks one state per upstream URL. Keys are only created on
// first use; there is no eviction because the upstream set is bounded by
// the module registry.
type AdaptiveLimit struct {
    mu    sync.Mutex
    cfg   config.ShellAdaptiveConfig
    state map[string]*adaptiveState
}

func NewAdaptiveLimit(cfg config.ShellAdaptiveConfig) *AdaptiveLimit {
    return &AdaptiveLimit{
        cfg:   cfg,
        state: make(map[string]*adaptiveState),
    }
}

// effectiveLocked returns the integer limit for an upstream, clamped to
// [Floor, Ceiling]. Caller must hold mu.
func (a *AdaptiveLimit) effectiveLocked(st *adaptiveState) int {
    lim := int(math.Ceil(st.limit))
    if lim < a.cfg.Floor {
        lim = a.cfg.Floor
    }
    if lim > a.cfg.Ceiling {
        lim = a.cfg.Ceiling
    }
    return lim
}

// Acquire takes one in-flight slot for the upstream. Rejected callers get a
// positive Retry-After and must not dial.
func (a *AdaptiveLimit) Acquire(upstream string) (bool, time.Duration) {
    if !a.cfg.Enabled {
        return true, 0
    }
    a.mu.Lock()
    defer a.mu.Unlock()
    st := a.state[upstream]
    if st == nil {
        st = &adaptiveState{limit: float64(a.cfg.Ceiling)}
        a.state[upstream] = st
    }
    if st.inflight >= a.effectiveLocked(st) {
        slog.Warn("adaptive limit rejecting request: inflight at measured limit",
            "upstream", upstream, "inflight", st.inflight, "limit", a.effectiveLocked(st))
        return false, adaptiveRetryAfter
    }
    st.inflight++
    return true, 0
}

// Release returns the slot and feeds the completed request's RTT into the
// Gradient2 update. A disabled limiter ignores the sample entirely.
func (a *AdaptiveLimit) Release(upstream string, rtt time.Duration) {
    if !a.cfg.Enabled {
        return
    }
    a.mu.Lock()
    defer a.mu.Unlock()
    st := a.state[upstream]
    if st == nil {
        return
    }
    if st.inflight > 0 {
        st.inflight--
    }
    seconds := rtt.Seconds()
    if !st.seeded {
        st.seeded = true
        st.short = seconds
        st.long = seconds
        return
    }
    st.short = st.short + adaptiveFastAlpha*(seconds-st.short)
    st.long = st.long + adaptiveSlowAlpha*(seconds-st.long)
    prev := a.effectiveLocked(st)
    if st.short > st.long*adaptiveQueueHeadroom {
        gradient := st.long / st.short
        if gradient < adaptiveMinGradient {
            gradient = adaptiveMinGradient
        }
        st.limit *= gradient
        slog.Info("adaptive limit shrunk: queueing trend",
            "upstream", upstream, "limit", a.effectiveLocked(st),
            "rtt_short", st.short, "rtt_long", st.long)
    } else if a.effectiveLocked(st) < a.cfg.Ceiling {
        st.limit = math.Min(st.limit+1, float64(a.cfg.Ceiling))
        slog.Debug("adaptive limit grew: no queueing trend",
            "upstream", upstream, "limit", a.effectiveLocked(st))
    }
    if a.effectiveLocked(st) != prev {
        slog.Info("adaptive limit changed", "upstream", upstream,
            "from", prev, "to", a.effectiveLocked(st))
    }
}

// EffectiveLimit exposes the current clamped limit for tests and metrics.
func (a *AdaptiveLimit) EffectiveLimit(upstream string) int {
    a.mu.Lock()
    defer a.mu.Unlock()
    st := a.state[upstream]
    if st == nil {
        return a.cfg.Ceiling
    }
    return a.effectiveLocked(st)
}

// SetAdaptiveLimit wires the limiter into the proxy (server setup; same
// pattern as SetUpstreamCooldown). Nil disables (default).
func (p *Proxy) SetAdaptiveLimit(al *AdaptiveLimit) {
    p.adaptive = al
}
