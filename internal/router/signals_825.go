package router

// #825: consumption of the decision-grade fusion-mlx gauges. Three arms
// inside the legacy chain (decideLocked), all gated on
// routing.signals.enabled (default off = byte-identical legacy):
//
//   - signalsAdmissionLocked — runs right after the P0.5 collection-error
//     check, BEFORE P1: engine memory-pressure CRITICAL refuses new local
//     requests (local_mem_pressure_offload); queue pressure (queued prompt
//     tokens AND head-of-line wait over threshold) spills batch traffic
//     first, interactive only at 2x/elevated (queue_sla_spillover).
//   - prefixAffinityLocked — runs after the P4 token-budget divert and
//     before the P4.5 ratio checks: a high prefix-cache hit rate under
//     NORMAL pressure pins prefix-heavy requests local (local_kv_hit),
//     because a warm KV prefix makes the local re-prefill cheap enough to
//     beat the predicted-output ratio heuristic.
//
// Hysteresis (#825) wraps P1/P1.5: dual-threshold enter/exit pairs. Enter
// stays at local_priority.max_*_memory_ratio; once tripped, local stays
// offloaded until the ratio falls to routing.hysteresis.*_exit_ratio, so a
// load signal oscillating inside the band does not flap routing every
// collector interval. Disabled = single-threshold legacy behavior.

import (
    "log/slog"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/hardware"
)

// systemMemoryOffload reports whether the P1 system-memory overload should
// divert this request, applying the #825 exit-ratio stickiness when
// hysteresis is enabled. hysMu is a leaf lock (never held with breakerMu).
func (e *Engine) systemMemoryOffload(ratio float64, cfg *config.ConfigSnapshot) bool {
    enter := cfg.Config.Routing.LocalPriority.MaxSystemMemoryRatio
    hy := cfg.Config.Routing.Hysteresis
    if !hy.Enabled {
        return ratio > enter
    }
    e.hysMu.Lock()
    defer e.hysMu.Unlock()
    switch {
    case ratio > enter:
        if !e.hysSystemTripped {
            slog.Info("system memory hysteresis enter", "ratio", ratio, "enter", enter)
        }
        e.hysSystemTripped = true
    case e.hysSystemTripped && ratio <= hy.SystemMemoryExitRatio:
        slog.Info("system memory hysteresis exit", "ratio", ratio, "exit", hy.SystemMemoryExitRatio)
        e.hysSystemTripped = false
    }
    return e.hysSystemTripped
}

// mlxMemoryOffload is the P1.5 counterpart of systemMemoryOffload.
func (e *Engine) mlxMemoryOffload(ratio float64, cfg *config.ConfigSnapshot) bool {
    enter := cfg.Config.Routing.LocalPriority.MaxMLXMemoryRatio
    hy := cfg.Config.Routing.Hysteresis
    if !hy.Enabled {
        return ratio > enter
    }
    e.hysMu.Lock()
    defer e.hysMu.Unlock()
    switch {
    case ratio > enter:
        if !e.hysMLXTripped {
            slog.Info("mlx memory hysteresis enter", "ratio", ratio, "enter", enter)
        }
        e.hysMLXTripped = true
    case e.hysMLXTripped && ratio <= hy.MLXMemoryExitRatio:
        slog.Info("mlx memory hysteresis exit", "ratio", ratio, "exit", hy.MLXMemoryExitRatio)
        e.hysMLXTripped = false
    }
    return e.hysMLXTripped
}

// signalsAdmissionLocked returns a cloud divert when the engine's own
// pressure/queue gauges refuse new local work, or nil to fall through to
// P1. hw is the latest collector sample; zero-valued new gauges (older
// fusion-mlx) leave every arm inert. Caller holds breakerMu.RLock.
func (e *Engine) signalsAdmissionLocked(cfg *config.ConfigSnapshot, req *RouteRequest, snap routeSnapshot, hw *hardware.HardwareMetrics, trips *[]string) *RouteDecision {
    sg := cfg.Config.Routing.Signals
    if !sg.Enabled {
        return nil
    }

    // Arm 1: engine memory-pressure verdict — CRITICAL refuses new local
    // requests for both traffic classes. The engine computes this from
    // wired/active memory it owns, so it is the strongest admission signal.
    if hw.MLXMemoryPressureLevel >= 2 {
        *trips = append(*trips, "memory_pressure_critical")
        slog.Warn("mlx memory pressure critical, diverting to cloud",
            "model", req.Model, "pressure_level", hw.MLXMemoryPressureLevel)
        d := &RouteDecision{Backend: CloudBackend, Reason: "local_mem_pressure_offload"}
        d.Receipt = append(d.Receipt, ReceiptEntry{Candidate: "local", Verdict: "rejected", Reason: d.Reason})
        return e.cloudOrFallbackLocked(cfg, req, snap, d)
    }

    // Arm 2: queue pressure — BOTH thresholds must exceed (one alone is
    // noise: a single 32K prompt can spike queued tokens without a queue).
    queued := hw.MLXQueuedPromptTokens
    wait := hw.MLXHeadOfLineWaitMS
    if queued < sg.QueuedPromptTokens || wait < sg.HeadOfLineWaitMS {
        return nil
    }
    elevated := hw.MLXMemoryPressureLevel >= 1
    interactive := req.RequestClass != "batch"
    if interactive && queued < 2*sg.QueuedPromptTokens && !elevated {
        // Interactive traffic keeps its low-latency local slots unless the
        // queue is deep (2x) or pressure is already elevated.
        return nil
    }
    slog.Warn("mlx queue pressure spill", "model", req.Model,
        "queued_prompt_tokens", queued, "head_of_line_wait_ms", wait,
        "request_class", req.RequestClass)
    d := &RouteDecision{Backend: CloudBackend, Reason: "queue_sla_spillover"}
    d.Receipt = append(d.Receipt, ReceiptEntry{Candidate: "local", Verdict: "rejected", Reason: d.Reason})
    return e.cloudOrFallbackLocked(cfg, req, snap, d)
}

// prefixAffinityLocked returns a local pin when the prefix-cache hit rate
// is high under NORMAL pressure, or nil. Runs after the P4 token-budget
// divert so a cold huge-prompt request still takes the token threshold;
// only requests that survive it get the warmth bonus over the P4.5 ratio
// heuristics. Caller holds breakerMu.RLock.
func (e *Engine) prefixAffinityLocked(cfg *config.ConfigSnapshot, req *RouteRequest, hw *hardware.HardwareMetrics) *RouteDecision {
    sg := cfg.Config.Routing.Signals
    if !sg.Enabled || e.CircuitBreakerState(string(LocalBackend)) == StateOpen {
        return nil
    }
    if hw.MLXPrefixHitRate < sg.PrefixHitRatio || hw.MLXMemoryPressureLevel != 0 {
        // Cold cache or the engine is already under pressure — never fight
        // the memory guard for a cache bonus.
        return nil
    }
    if hw.MLXQueuedPromptTokens >= sg.QueuedPromptTokens {
        return nil
    }
    slog.Info("prefix cache affinity pinning local",
        "model", req.Model, "prefix_hit_rate", hw.MLXPrefixHitRate)
    return &RouteDecision{Backend: LocalBackend, Reason: "local_kv_hit"}
}
