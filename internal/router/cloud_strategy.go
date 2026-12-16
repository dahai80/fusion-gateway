package router

import (
    "log/slog"
    "math/rand"
    "slices"
    "sync"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
)

type CloudStrategy struct {
    mu             sync.RWMutex
    cfg            config.CloudRoutingConfig
    latencyTracker *LatencyTracker
    counter        map[string]int
    // usage (G1) counts selections per backend for the "usage" strategy;
    // it is fed by every Select call regardless of the active strategy so
    // switching strategies mid-flight still has data.
    usage map[string]int
    // cooldown state (G1): consecutive-failure streaks and the per-backend
    // cooldown deadline. The gate always consults the CURRENT config's
    // CooldownSeconds, so a reload that disables cooldown deactivates the
    // state immediately (#541 lesson: state must not outlive its config).
    cooldownUntil map[string]time.Time
    failures      map[string]int
    routeSuccess  map[string]time.Time
    routeFailure  map[string]time.Time
    // eventHook (governance dashboard) receives cooldown arm/clear events
    // for the fg_gateway_events stream. Called OUTSIDE cs.mu (the hook does
    // persistence I/O); nil = log-only.
    eventHook func(level, event string, detail map[string]any)
}

// SetEventHook installs the structured-event sink (server wiring, once at
// startup before serving).
func (cs *CloudStrategy) SetEventHook(hook func(level, event string, detail map[string]any)) {
    cs.mu.Lock()
    cs.eventHook = hook
    cs.mu.Unlock()
}

func NewCloudStrategy(cfg config.CloudRoutingConfig, lt *LatencyTracker) *CloudStrategy {
    return &CloudStrategy{
        cfg:            cfg,
        latencyTracker: lt,
        counter:        make(map[string]int),
        usage:          make(map[string]int),
        cooldownUntil:  make(map[string]time.Time),
        failures:       make(map[string]int),
        routeSuccess:   make(map[string]time.Time),
        routeFailure:   make(map[string]time.Time),
    }
}

func (cs *CloudStrategy) UpdateConfig(cfg config.CloudRoutingConfig) {
    cs.mu.Lock()
    defer cs.mu.Unlock()
    cs.cfg = cfg
    slog.Info("cloud strategy config updated", "strategy", cfg.Strategy)
}

func (cs *CloudStrategy) Select(backends []string) string {
    if len(backends) == 0 {
        return ""
    }
    cs.mu.RLock()
    cfg := cs.cfg
    cs.mu.RUnlock()

    // Check before cooldown filtering: cooldown is temporary, removal is not.
    if cfg.Strategy == "weight" && !slices.ContainsFunc(backends, func(name string) bool {
        return cfg.CloudWeights[name] > 0
    }) {
        for _, weight := range cfg.CloudWeights {
            if weight > 0 {
                slog.Warn("no cloud backend matches a configured positive weight; keeping the default backend",
                    "key", "cloud_routing.cloud_weights")
                return ""
            }
        }
    }
    if len(backends) == 1 {
        cs.recordUsage(backends[0])
        return backends[0]
    }

    candidates := backends
    if cfg.CooldownSeconds > 0 {
        candidates = cs.filterCooled(backends)
    }

    var chosen string
    switch cfg.Strategy {
    case "latency":
        chosen = cs.selectByLatency(candidates)
    case "cost":
        chosen = cs.selectByCost(candidates)
    case "weight":
        chosen = cs.selectByWeight(candidates, cfg.CloudWeights)
    case "least-busy":
        chosen = cs.selectLeastBusy(candidates)
    case "usage":
        chosen = cs.selectByUsage(candidates)
    case "round-robin":
        chosen = cs.selectRoundRobin(candidates)
    default:
        chosen = candidates[0]
    }
    cs.recordUsage(chosen)
    return chosen
}

// filterCooled drops backends whose cooldown window is still active. When
// every candidate is cooled it returns the full list: cooldown must never
// turn into a self-inflicted outage — availability beats stickiness.
func (cs *CloudStrategy) filterCooled(backends []string) []string {
    now := time.Now()
    cs.mu.RLock()
    defer cs.mu.RUnlock()

    live := make([]string, 0, len(backends))
    for _, b := range backends {
        if until, ok := cs.cooldownUntil[b]; ok && now.Before(until) {
            continue
        }
        live = append(live, b)
    }
    if len(live) == 0 {
        return backends
    }
    return live
}

// RecordOutcome feeds deployment health from the adapter layer (one call
// per cloud request outcome). A failure extends the streak and arms the
// cooldown at FailureThreshold (default 1); a success resets the streak and
// clears an active cooldown — a proven-healthy deployment is eligible again
// without waiting out the window.
func (cs *CloudStrategy) RecordRouteOutcome(backend, model string, ok bool) {
    if backend == "" || model == "" {
        return
    }
    key := backend + "\x00" + model
    now := time.Now()
    cs.mu.Lock()
    defer cs.mu.Unlock()
    _, trackedSuccess := cs.routeSuccess[key]
    _, trackedFailure := cs.routeFailure[key]
    if !trackedSuccess && !trackedFailure && len(cs.routeSuccess)+len(cs.routeFailure) >= 4096 {
        for _, times := range []map[string]time.Time{cs.routeSuccess, cs.routeFailure} {
            for candidate, at := range times {
                if now.Sub(at) > time.Hour {
                    delete(times, candidate)
                }
            }
        }
        if len(cs.routeSuccess)+len(cs.routeFailure) >= 4096 {
            slog.Warn("cloud route health cache full; discarding outcome", "backend", backend, "model", model)
            return
        }
    }
    if ok {
        cs.routeSuccess[key] = now
        delete(cs.routeFailure, key)
    } else {
        cs.routeFailure[key] = now
        delete(cs.routeSuccess, key)
    }
}

func (cs *CloudStrategy) RecentRouteSuccess(backend, model string, within time.Duration) bool {
    cs.mu.RLock()
    at := cs.routeSuccess[backend+"\x00"+model]
    cs.mu.RUnlock()
    return !at.IsZero() && time.Since(at) <= within
}

func (cs *CloudStrategy) RecentRouteFailure(backend, model string, within time.Duration) bool {
    cs.mu.RLock()
    at := cs.routeFailure[backend+"\x00"+model]
    cs.mu.RUnlock()
    return !at.IsZero() && time.Since(at) <= within
}

func (cs *CloudStrategy) RecordOutcome(backend string, ok bool) {
    // Governance events are collected under the lock and fired after it —
    // the hook does persistence I/O and must never run holding cs.mu.
    var firedLevel, firedEvent string
    var firedDetail map[string]any

    cs.mu.Lock()

    if ok {
        if cs.failures[backend] > 0 {
            delete(cs.failures, backend)
        }
        if _, cooled := cs.cooldownUntil[backend]; cooled {
            delete(cs.cooldownUntil, backend)
            slog.Info("cloud deployment cooldown cleared by success", "backend", backend)
            firedLevel, firedEvent = "info", "cloud_cooldown_cleared"
            firedDetail = map[string]any{"backend": backend, "reason": "success"}
        }
        cs.mu.Unlock()
        cs.fireEvent(firedLevel, firedEvent, firedDetail)
        return
    }

    threshold := cs.cfg.FailureThreshold
    if threshold <= 0 {
        threshold = 1
    }
    cs.failures[backend]++
    if cs.failures[backend] >= threshold && cs.cfg.CooldownSeconds > 0 {
        until := time.Now().Add(time.Duration(cs.cfg.CooldownSeconds) * time.Second)
        cs.cooldownUntil[backend] = until
        delete(cs.failures, backend)
        slog.Warn("cloud deployment cooled down after consecutive failures",
            "backend", backend, "cooldown_seconds", cs.cfg.CooldownSeconds, "cooldown_until", until.Format(time.RFC3339))
        firedLevel, firedEvent = "warn", "cloud_cooldown_armed"
        firedDetail = map[string]any{
            "backend":          backend,
            "cooldown_seconds": cs.cfg.CooldownSeconds,
            "cooldown_until":   until.Format(time.RFC3339),
        }
    }
    cs.mu.Unlock()
    cs.fireEvent(firedLevel, firedEvent, firedDetail)
}

// fireEvent invokes the hook when an event was collected; nil-hook and
// no-event paths are no-ops.
func (cs *CloudStrategy) fireEvent(level, event string, detail map[string]any) {
    if level == "" || event == "" {
        return
    }
    cs.mu.RLock()
    hook := cs.eventHook
    cs.mu.RUnlock()
    if hook != nil {
        hook(level, event, detail)
    }
}

func (cs *CloudStrategy) recordUsage(backend string) {
    if backend == "" {
        return
    }
    cs.mu.Lock()
    cs.usage[backend]++
    cs.mu.Unlock()
}

func (cs *CloudStrategy) selectByUsage(backends []string) string {
    cs.mu.RLock()
    best := backends[0]
    bestCount := cs.usage[best]
    for _, b := range backends[1:] {
        if c := cs.usage[b]; c < bestCount {
            best = b
            bestCount = c
        }
    }
    cs.mu.RUnlock()
    slog.Debug("cloud strategy: usage selected", "backend", best, "selections", bestCount)
    return best
}

func (cs *CloudStrategy) selectByLatency(backends []string) string {
    if cs.latencyTracker == nil {
        return backends[0]
    }

    best := backends[0]
    bestLatency := cs.latencyTracker.P95(best)
    for _, b := range backends[1:] {
        lat := cs.latencyTracker.P95(b)
        if lat > 0 && (bestLatency <= 0 || lat < bestLatency) {
            best = b
            bestLatency = lat
        }
    }
    slog.Debug("cloud strategy: latency selected", "backend", best, "p95_ms", bestLatency.Milliseconds())
    return best
}

func (cs *CloudStrategy) selectByCost(backends []string) string {
    costOrder := map[string]int{
        "deepseek":     0,
        "groq":         1,
        "together":     2,
        "openai":       3,
        "anthropic":    3,
        "azure-openai": 3,
        "qianfan":      2,
        "volcengine":   2,
    }

    best := backends[0]
    bestCost := 999
    for _, b := range backends {
        if c, ok := costOrder[b]; ok && c < bestCost {
            best = b
            bestCost = c
        }
    }
    return best
}

func (cs *CloudStrategy) selectByWeight(backends []string, weights map[string]int) string {
    if len(weights) == 0 {
        return cs.selectRoundRobin(backends)
    }

    totalWeight := 0
    for _, b := range backends {
        if w, ok := weights[b]; ok {
            totalWeight += w
        }
    }

    if totalWeight == 0 {
        return cs.selectRoundRobin(backends)
    }

    r := rand.Intn(totalWeight)
    cumulative := 0
    for _, b := range backends {
        w := weights[b]
        cumulative += w
        if r < cumulative {
            return b
        }
    }

    return backends[0]
}

func (cs *CloudStrategy) selectLeastBusy(backends []string) string {
    if cs.latencyTracker == nil {
        return cs.selectRoundRobin(backends)
    }

    best := backends[0]
    bestCount := cs.latencyTracker.SampleCount(best)
    for _, b := range backends[1:] {
        count := cs.latencyTracker.SampleCount(b)
        if count < bestCount {
            best = b
            bestCount = count
        }
    }
    return best
}

func (cs *CloudStrategy) selectRoundRobin(backends []string) string {
    cs.mu.Lock()
    defer cs.mu.Unlock()

    idx := cs.counter["round_robin"]
    cs.counter["round_robin"] = idx + 1
    return backends[idx%len(backends)]
}
