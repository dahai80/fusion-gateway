package router

// #826: admission scoring v2.
//
// Part 1 — per-request KV footprint hard admission. estimatedKVFootprint
// mirrors fusion-mlx's own per-token KV geometry (mlx memory_monitor
// estimate_prompt_kv_bytes, the #1957 consumer): 2 (K+V) x kv_layers x
// tokens x kv_heads x head_dim x dtype_bytes. The chunked-prefill
// transient SDPA activation term is deliberately NOT modeled — it is
// per-chunk (bounded by the prefill step size, not the prompt length) and
// safety_margin_bytes covers it conservatively. Before selecting local,
// the request's prompt+predicted-output footprint must fit into live GPU
// headroom beyond the safety margin; otherwise the request diverts to
// cloud (allowed set + fallback still apply). Gated on
// routing.admission_v2.enabled; models without a kv_geometry entry are a
// no-op (older configs / unknown models keep current behavior).
//
// Part 2 — request-prefix-hash affinity. The server hashes the head of
// the flattened prompt (prefixHashForText); repeats within the TTL earn a
// local pin under NORMAL pressure — same repo context / system prompt
// across sessions converges to local even without a shared space_id.
// Bounded map + TTL eviction, same discipline as warmPrefixCap.

import (
    "context"
    "log/slog"
    "sync"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/hardware"
    "github.com/fusion-gateway/fusion-gateway/internal/tokenizer"
)

// budgetViewFromCtx lifts the tokenizer budget into the narrow view the
// admission arm consumes. Nil = no budget in context (estimator then uses
// zero tokens, which yields a zero footprint = no opinion).
func budgetViewFromCtx(ctx context.Context) *tokenBudgetView {
    if b, ok := tokenizer.BudgetFromContext(ctx); ok {
        return &tokenBudgetView{input: b.InputTokens, output: b.PredictOutputTokens}
    }
    return nil
}

// estimatedKVFootprint returns the request's peak KV increment in bytes
// using the shared fusion-mlx formula. Zero geometry = no opinion.
func estimatedKVFootprint(g config.KvGeometryConfig, promptTokens, outputTokens int) uint64 {
    if g.KvLayers <= 0 || g.KvHeads <= 0 || g.HeadDim <= 0 || g.DtypeBytes <= 0 {
        return 0
    }
    tokens := promptTokens + outputTokens
    if tokens <= 0 {
        return 0
    }
    return uint64(2) * uint64(g.KvLayers) * uint64(tokens) * uint64(g.KvHeads) * uint64(g.HeadDim) * uint64(g.DtypeBytes)
}

// admissionV2Locked refuses local when the estimated KV footprint does not
// fit live headroom. Returns nil (fall through) when disabled, the model
// has no geometry entry, or the estimate fits. Caller holds breakerMu.RLock.
func (e *Engine) admissionV2Locked(cfg *config.ConfigSnapshot, req *RouteRequest, snap routeSnapshot, hw *hardware.HardwareMetrics, budget *tokenBudgetView) *RouteDecision {
    av := cfg.Config.Routing.AdmissionV2
    if !av.Enabled || req.Model == "" {
        return nil
    }
    g, ok := av.KvGeometry[req.Model]
    if !ok {
        return nil
    }
    if hw.GPUAllocMemory == 0 || hw.GPUInUseMemory == 0 {
        return nil // no live headroom opinion — inert
    }
    promptTokens, outputTokens := 0, 0
    if budget != nil {
        promptTokens, outputTokens = budget.input, budget.output
    }
    footprint := estimatedKVFootprint(g, promptTokens, outputTokens)
    if footprint == 0 {
        return nil
    }
    headroom := hw.GPUAllocMemory - hw.GPUInUseMemory
    if headroom >= av.SafetyMarginBytes+footprint {
        return nil
    }
    slog.Warn("kv footprint exceeds headroom, diverting to cloud",
        "model", req.Model,
        "footprint_bytes", footprint,
        "headroom_bytes", headroom,
        "safety_margin_bytes", av.SafetyMarginBytes,
        "prompt_tokens", promptTokens, "output_tokens", outputTokens)
    d := &RouteDecision{Backend: CloudBackend, Reason: "kv_footprint_exceeded"}
    d.Receipt = append(d.Receipt, ReceiptEntry{Candidate: "local", Verdict: "rejected", Reason: d.Reason})
    return e.cloudOrFallbackLocked(cfg, req, snap, d)
}

// tokenBudgetView is a narrow accessor over the tokenizer budget so
// admission_826.go does not import the tokenizer package wholesale.
type tokenBudgetView struct {
    input, output int
}

// prefixAffinityState is the bounded prefix-hash map (part 2).
type prefixAffinityState struct {
    mu       sync.Mutex
    max      int
    ttl      time.Duration
    minHits  int
    entries  map[string]*prefixAffinityEntry
    now      func() time.Time
}

type prefixAffinityEntry struct {
    hits     int
    lastSeen time.Time
}

func newPrefixAffinityState(cfg config.PrefixAffinityConfig) *prefixAffinityState {
    ttl := time.Duration(cfg.TTLSeconds) * time.Second
    if ttl <= 0 {
        ttl = time.Hour
    }
    max := cfg.MaxEntries
    if max <= 0 {
        max = 4096
    }
    minHits := cfg.MinHits
    if minHits < 2 {
        minHits = 2
    }
    return &prefixAffinityState{
        max:     max,
        ttl:     ttl,
        minHits: minHits,
        entries: make(map[string]*prefixAffinityEntry),
        now:     time.Now,
    }
}

// observe records a request with this prefix hash and returns true when
// the prefix has enough hits to earn the affinity pin. Evicts idle
// entries past the TTL and the oldest under cap pressure.
func (p *prefixAffinityState) observe(hash string) bool {
    if hash == "" {
        return false
    }
    p.mu.Lock()
    defer p.mu.Unlock()
    now := p.now()

    // TTL sweep + cap eviction (oldest lastSeen first, same as the
    // task-budget ledger discipline).
    for k, e := range p.entries {
        if now.Sub(e.lastSeen) > p.ttl {
            delete(p.entries, k)
        }
    }
    for len(p.entries) >= p.max {
        oldestKey := ""
        var oldest time.Time
        for k, e := range p.entries {
            if oldestKey == "" || e.lastSeen.Before(oldest) {
                oldestKey, oldest = k, e.lastSeen
            }
        }
        if oldestKey == "" {
            break
        }
        delete(p.entries, oldestKey)
    }

    e, ok := p.entries[hash]
    if !ok {
        p.entries[hash] = &prefixAffinityEntry{hits: 1, lastSeen: now}
        return false
    }
    e.hits++
    e.lastSeen = now
    return e.hits >= p.minHits
}

// prefixAffinityLocked returns a local pin when the request's prefix hash
// has enough repeats and the engine is under NORMAL pressure. Caller holds
// breakerMu.RLock. Nil when disabled, cold, or pressured — never fight the
// memory guard for a cache bonus.
func (e *Engine) prefixAffinityV2Locked(cfg *config.ConfigSnapshot, req *RouteRequest, hw *hardware.HardwareMetrics) *RouteDecision {
    pa := cfg.Config.Routing.PrefixAffinity
    if !pa.Enabled || e.prefixAffinity == nil {
        return nil
    }
    if e.CircuitBreakerState(string(LocalBackend)) == StateOpen {
        return nil
    }
    if hw.MLXMemoryPressureLevel != 0 {
        return nil
    }
    if !e.prefixAffinity.observe(req.PrefixHash) {
        return nil
    }
    tag := req.PrefixHash
    if len(tag) > 12 {
        tag = tag[:12]
    }
    slog.Info("request prefix affinity pinning local",
        "model", req.Model, "prefix_hash", tag)
    return &RouteDecision{Backend: LocalBackend, Reason: "local_prefix_affinity"}
}
