package router

import (
    "context"
    "encoding/json"
    "fmt"
    "log/slog"
    "net/http"
    "strings"
    "sync"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/hardware"
    "github.com/fusion-gateway/fusion-gateway/internal/observability"
    "github.com/fusion-gateway/fusion-gateway/internal/tokenizer"
)

type Backend string

const (
    LocalBackend   Backend = "local"
    CloudBackend   Backend = "cloud"
    ClusterBackend Backend = "cluster"
)

type RequestType string

const (
    RequestTypeChat      RequestType = "chat"
    RequestTypeEmbedding RequestType = "embedding"
    RequestTypeRerank    RequestType = "rerank"
)

// reqIsChat (#868): the server layer leaves RouteRequest.Type empty for chat
// traffic (zero value); only embeddings/rerank set an explicit type. Treat
// both "" and "chat" as chat for master chat delegation.
func reqIsChat(req *RouteRequest) bool {
    return req.Type == "" || req.Type == RequestTypeChat
}

// defaultRatioMinInputTokens is the floor below which the output/input ratio
// check is skipped when config does not set output_input_ratio_min_input_tokens.
// Tiny prompts produce statistically meaningless ratios (issue #48).
const defaultRatioMinInputTokens = 32

type RouteDecision struct {
    Backend     Backend
    Reason      string
    NodeID      string
    CloudTarget string
    // Adapter names the LoRA adapter (e.g. "lora-code") that the server layer
    // must hot-mount on fusion-mlx via the per-request "adapters" field before
    // forwarding. Empty = no adapter swap (bare base model). Set only by the
    // intent:code path. See fusion-gateway UDS zero-copy + intent-routing.
    Adapter string
    // Rejected signals the request is blocked by the laya-guard safety check
    // (issue #195). The server layer must return HTTP 403 with RejectDetail as
    // the JSON body. When true, Backend is unused — the request never reaches
    // fusion-mlx. RejectDetail is a JSON string: {"dimension","score","threshold"}.
    Rejected     bool
    RejectDetail string
    // RejectStatus overrides the HTTP status the server layer returns for a
    // Rejected decision. Zero = default 403 (laya guard / qualified lock).
    // Set to 503 when the rejection is an honest "local-only model, local
    // breaker open" overloaded condition (issue #429) — retryable, unlike a
    // permission 403.
    RejectStatus int
    // RejectRetryAfter (#708): seconds of backoff the caller should honor,
    // emitted as the Retry-After header by writeRouteRejection. Zero = no
    // header (permission-class rejections never ask the client to retry).
    RejectRetryAfter int
    // RFC-012 2b (#800): routing receipt — decision + rejected-candidate
    // reasons, metadata only (never prompt content). nil when empty.
    Receipt []ReceiptEntry
    // DecideMS is the wall time the routing decision took (pre-dispatch, so
    // model TTFT is excluded by construction). Acceptance target: <50ms.
    DecideMS float64
    // PriceVersion identifies the pricing table used for the receipt's
    // priced/unpriced verdicts (RFC-012 2b: price versions are recorded).
    PriceVersion string
    // Tier (#820): the routing.tiers ladder label of the picked model
    // (L0-L3). Empty when no group matches or tiers are unconfigured.
    Tier string
    // EstCostUSD (#804): pre-dispatch equivalent-cost estimate for the
    // picked backend from the tokenizer budget (RFC-012 formula, cached
    // tokens = 0 — a conservative upper bound). 0 when unpriced or when
    // the backend prices only against post-dispatch GPU wall seconds.
    EstCostUSD float64
    CanaryGroup string
    CanaryAdapter string
    CanaryGeneration uint64
    Role string
}

type RouteRequest struct {
    Model    string
    Role string
    Messages interface{}
    // Text is the flattened request text (last user message for chat). Populated
    // by the server for the D4 semantic intent classifier (issue #22) so the
    // router need not depend on the adapter message type. Empty for non-text
    // requests (embeddings/rerank) where classification is not meaningful.
    Text    string
    Stream  bool
    Tools   interface{}
    Type    RequestType
    SpaceID string
    // Workload (#952): validated X-Fusion-Workload value (grounding /
    // planner / tts / asr). Consumed by the governor LAN-offload divert;
    // empty or unknown = no workload steering.
    Workload string
    // HarnessState (#805): transition context from the calling harness via
    // X-Fusion-Harness-State. "degrade" escalates the request to cloud
    // (RFC stage 4b) when rfc_stages are enabled — the harness has seen
    // repeated local failures and needs a stronger model to break the loop.
    HarnessState string
    // TierHint (#820): validated X-Fusion-Tier value (local_preferred /
    // advisor / cloud_required; auto and unknown = no hint). Steering is
    // deterministic — see internal/router/tiers_820.go.
    TierHint string
    // EscalationFailures / LastErrorCode (#821): the calling harness's
    // consecutive-failure report from X-Fusion-Escalation. Honored only
    // from the trusted plane (router-side trust gate); untrusted callers'
    // reports are ignored.
    EscalationFailures int
    LastErrorCode      string
    // LastErrorClass (#833): caller-declared failure provenance from
    // X-Fusion-Escalation ("security" | "operational"). Consumed by
    // escalationGuardBlocked — only "operational" clears the fail-closed
    // guard-block gate; absent/unknown provenance never escalates.
    LastErrorClass string
    // ForceLocal (#822): server-side hard-budget downgrade — when non-empty
    // (reason string), the request is pinned to the local backend if the
    // #800 allowed set still permits it and the local breaker is not open;
    // otherwise it falls through to the normal chain.
    ForceLocal string
    // DeadlineMS (#823): the caller's relative remaining deadline budget in
    // ms from X-Fusion-Deadline (0 = absent). Consumed by
    // internal/router/deadline_823.go — the privacy allowed set still wins.
    DeadlineMS int
    // RequestClass (#825): caller-declared traffic class from
    // X-Fusion-Request-Class ("batch" spills to cloud at the queue-pressure
    // threshold; "interactive" or empty gets the relaxed 2x/elevated bar).
    // Advisory only — memory-pressure CRITICAL spills both classes.
    RequestClass string
    // PrefixHash (#826): SHA-256 head of the flattened prompt (see
    // prefixHashForText) — repeats within the TTL earn the
    // routing.prefix_affinity local pin. Empty = absent/disabled.
    PrefixHash string
}

type ClusterSelector interface {
    HealthyNodes() int
    SelectNode(strategy string) (nodeID string, err error)
    // HealthyNodesByPlatform returns healthy node count for a given platform
    // (D4 dispatch-by-platform, issue #23/#25). Empty platform = all nodes.
    HealthyNodesByPlatform(platform string) int
    // SelectNodeByPlatform selects a healthy node on the given platform.
    // Empty platform falls back to platform-agnostic selection.
    SelectNodeByPlatform(strategy, platform string) (nodeID string, err error)
    // HealthyNodesByModel returns healthy node count that serve the given
    // model (model-aware cluster routing, issue #95). Empty model = all nodes.
    HealthyNodesByModel(model string) int
    // SelectNodeByModel selects a healthy node that serves the given model.
    // Empty model falls back to platform-agnostic selection. Error when no
    // healthy node serves the model (caller falls through to cloud).
    // maxConcurrent (>0) skips nodes whose in-flight slots are full (#102).
    SelectNodeByModel(strategy, model string, maxConcurrent int) (nodeID string, err error)
    // MarkNodeBreakerOpen marks nodeID not-selectable: the router's per-node
    // circuit breaker tripped open (R8). The node stays healthy but is skipped
    // by SelectNode* until MarkNodeBreakerClosed. This push makes Discovery the
    // single source of truth for routability, eliminating the prior post-hoc
    // bypass where Discovery reported a node routable while the router refused.
    MarkNodeBreakerOpen(nodeID string)
    // MarkNodeBreakerClosed clears the breaker-bypass flag (R8): the breaker
    // recovered to closed, the node is selectable again.
    MarkNodeBreakerClosed(nodeID string)
    // NodePlatform returns the platform tag of the node (#150 Gap2), or "" when
    // the node is unknown. Used by HA routing to confirm a SelectNodeByModel
    // pick is a local-class mac peer (not a cuda/other node that also serves
    // the model). Exposed on the interface so the router does not depend on the
    // concrete Discovery/Node types.
    NodePlatform(nodeID string) string
}

type Engine struct {
    // E8 (audit): Engine.mu was a single RWMutex serializing breakers,
    // session affinity, hardware metrics, and local in-flight wiring. The
    // audit's runtime premise was already mitigated (L1 lock-free Trip,
    // B1 intent classification outside RLock, SessionAffinity/Collector
    // self-lock, atomic in-flight). This split codifies per-concern locks so
    // the one genuinely contended write (breaker map rebuild in
    // DrainAndApply + lazy node create) gets its own lock, and the
    // rare-write wiring fields (cfg/localReady/localInFlight/localModels/
    // classifiers/adapterLookup/cluster/localQueue) share a second.
    // affinityMu/hardwareMu guard pointers that are currently immutable
    // post-construction (future-proof against a later reset). Contract:
    // NO goroutine holds two of these at once — Decide takes inFlightMu
    // (snapshot wiring), releases, then breakerMu (breaker reads).
    // DrainAndApply/RecordNode* use separate sequential windows. Leaf locks
    // (affinity/hardware) never nest. Zero lock-ordering surface.
    breakerMu  sync.RWMutex
    affinityMu sync.RWMutex
    hardwareMu sync.RWMutex
    inFlightMu sync.RWMutex
    // #825 hysteresis sticky state for P1/P1.5 — own leaf lock, mutated only
    // from decideLocked under breakerMu.RLock (never nested with breakerMu).
    hysMu             sync.Mutex
    hysSystemTripped  bool
    hysMLXTripped     bool
    // #826: bounded request-prefix-hash affinity map (routing.prefix_affinity).
    prefixAffinity *prefixAffinityState
    // #836: nightly-flywheel canary registry (routing.canary). Always
    // constructed so hot-reload can enable routing.canary without a restart
    // (#617 boot-time-state trap); disabled = Apply consults nothing.
    canary *CanaryRegistry
    canaryRollback *CanaryRollbackController
    // #832: optional routing-decision event sink (fusion-event UDS bus).
    // Nil = emission disabled; wired once at startup by main.go.
    routingEventSink RoutingEventSink

    cfg             *config.ConfigSnapshot
    hwCollector     *hardware.Collector
    breakers        map[string]*CircuitBreaker
    // #805 RFC stage 2: per-(session, model) warm KV prefix memory, fed
    // from response usage (RecordWarmPrefix) and read by the warm-prefix
    // affinity stage. Bounded at warmPrefixCap entries (rfc_stages_805.go).
    warmMu      sync.RWMutex
    warmPrefix  map[warmKey]int64
    // nodeBreakers holds a per-node circuit breaker keyed by node ID (RR5,
    // audit P1). The prior design had a single "cluster" breaker: one bad
    // node's failures accumulated into it and tripped the whole cluster,
    // poisoning the N-1 healthy nodes (all traffic forced to cloud). Per-node
    // breakers isolate a failing node — it trips itself and traffic bypasses
    // it, while healthy nodes keep serving. The cluster breaker stays as an
    // aggregate view (cluster-wide conditions), never tripped by a single
    // node's failures. Lazy-created on first record/lookup.
    nodeBreakers    map[string]*CircuitBreaker
    localReady      bool
    localInFlight   func() int64
    localModels     func() map[string]bool
    localProviderReady bool
    // governorOffload (#952): tier-aware LAN-offload divert hook (nil = off).
    governorOffload func(req *RouteRequest) *RouteDecision
    // cloudEmbeddingCapable (#750): wired from the adapter pool — true when
    // at least one cloud (non-local, non-anthropic-protocol) provider can
    // serve /v1/embeddings + /v1/rerank. False (default) means a blind
    // cloud divert for embedding/rerank is a guaranteed failure (observed:
    // anthropic adapter "embeddings not supported"), so the engine rejects
    // with 429 + Retry-After instead.
    cloudEmbeddingCapable bool
    cluster         ClusterSelector
    sessionAffinity *SessionAffinity
    classifier      IntentClassifier
    // heuristicClassifier is the in-process sub-ms intent classifier that
    // replaces the sync LLM RouterLightClassifier on the code path (latency
    // lever for <20ms gateway overhead). Wired via SetHeuristicClassifier;
    // nil = disabled (fall through to classifier/rule chain). Same
    // IntentClassifier interface so the engine treats both uniformly.
    heuristicClassifier IntentClassifier
    // adapterLookup is a read-only view over the local LoRA adapter index
    // (Stream D). Wired via SetAdapterLookup; nil = no index available, so
    // code-adapter validation is skipped (best-effort, log-only on miss).
    adapterLookup AdapterLookup
    // localQueue is the opt-in FIFO wait-queue over local inference slots,
    // engaged ONLY when routing.mode=local AND queue_enabled (#102 ADR-001
    // sub-task 3). nil in hybrid/cloud mode — the engine falls back to cloud
    // instead of queueing, so the handler never gates. The handler (not the
    // engine) calls Acquire before forwarding; the engine stays pure (no
    // blocking). QueueTimeout lives in config so hot-reload can tune it.
    localQueue *slotQueue
    // tierQueue is the #159 3-tier priority admission queue (heavy/general/
    // light), an opt-in alternative to localQueue engaged when
    // routing.tier_queue.enabled (still requires mode=local). nil otherwise —
    // the handler falls back to localQueue (single-tier) or no queue. The
    // handler gates before forwarding; the engine stays pure (no blocking).
    tierQueue *TierQueue
    fairQueue *fairQueue
    // eventRecorder is the P3b structured-audit hook: breaker trip transitions
    // land in fg_gateway_events so the anomaly detector (plan §15.1 熔断异常)
    // has a durable signal. Wired via SetEventRecorder; nil = not wired. The
    // callback must be non-blocking (pg.Sink.RecordEvent satisfies this).
    eventRecorder func(level, event string, detail map[string]any)
}

// SetEventRecorder wires the structured-audit hook for breaker trips. The
// callback fires after every open transition (force-Trip and failure
// threshold), outside any engine lock; it must not block.
func (e *Engine) SetEventRecorder(fn func(level, event string, detail map[string]any)) {
    e.eventRecorder = fn
}

// routeSnapshot is the read-only capture of every wiring field Decide needs,
// snapshotted under a single inFlightMu.RLock (plus the leaf affinity/hardware
// pointer reads) and RELEASED before breakerMu is taken for decideLocked. E8:
// the hot path must never hold inFlightMu and breakerMu simultaneously (no
// lock nesting -> no lock-ordering deadlock). The breakers are NOT in the
// snapshot — they are read under breakerMu inside decideLocked/tryCluster*
// because they are the one contended write surface.
type routeSnapshot struct {
    localReady          bool
    localInFlight       func() int64
    localModels         func() map[string]bool
    localProviderReady  bool
    // governorOffload (#952): tier-aware LAN-offload divert hook (nil = off).
    governorOffload     func(req *RouteRequest) *RouteDecision
    hwCollector         *hardware.Collector
    sessionAffinity     *SessionAffinity
    classifier          IntentClassifier
    heuristicClassifier IntentClassifier
    adapterLookup       AdapterLookup
    cluster             ClusterSelector
    localQueue          *slotQueue
}

func NewEngine(cfg *config.ConfigSnapshot, hwCollector *hardware.Collector) *Engine {
    // #577: breakers carry their backend identity so transitions log it.
    breakers := map[string]*CircuitBreaker{
        "local":   newNamedBreaker("local", cfg.Config.Routing.CircuitBreaker),
        "cloud":   newNamedBreaker("cloud", cfg.Config.Routing.CircuitBreaker),
        "cluster": newNamedBreaker("cluster", cfg.Config.Routing.CircuitBreaker),
    }

    e := &Engine{
        cfg:             cfg,
        hwCollector:     hwCollector,
        breakers:        breakers,
        nodeBreakers:    make(map[string]*CircuitBreaker),
        localReady:      false,
        localInFlight:   func() int64 { return 0 },
        localModels:     func() map[string]bool { return nil },
    localProviderReady: true,
        sessionAffinity: NewSessionAffinity(30 * time.Minute),
        classifier:      NoopClassifier{},
        // #826: bounded prefix-hash map — always constructed so hot-reload
        // can enable routing.prefix_affinity without a restart (the #617
        // boot-time-state trap); disabled = observe is never called.
        prefixAffinity: newPrefixAffinityState(cfg.Config.Routing.PrefixAffinity),
        // #836: canary registry — persisted state restored when a data dir
        // is configured (empty dir = in-memory only).
        canary: newCanaryRegistry(cfg),
    }
    e.canaryRollback = newCanaryRollbackController(e, cfg)

    // Sub-task 3 (#102 ADR-001): opt-in local wait-queue, engaged ONLY in
    // mode=local + queue_enabled. In hybrid/cloud mode the engine falls back
    // to cloud (no queue), so localQueue stays nil and the handler never
    // gates — zero behavior change for the default hybrid path.
    e.localQueue = buildLocalQueue(cfg)
    // #159: opt-in 3-tier priority queue (alternative to localQueue). Still
    // mode=local only; tier_queue.enabled gates it independently. The handler
    // prefers tierQueue when set, else localQueue.
    e.tierQueue = buildTierQueue(cfg)
    e.fairQueue = buildFairQueue(cfg)

    return e
}

// buildLocalQueue constructs the opt-in local wait-queue from a config
// snapshot: a *slotQueue when routing.mode=local AND
// local_priority.queue_enabled, else nil. Shared between NewEngine (initial
// build) and DrainAndApply (hot-reload rebuild, RR6) so both sites stay in
// sync — the queue is NEVER silently left stale across a config change.
// max_concurrent<=0 defaults to 8 (same as the original inline build).
func buildLocalQueue(cfg *config.ConfigSnapshot) *slotQueue {
    if cfg.Config.Routing.Mode != "local" || !cfg.Config.Routing.LocalPriority.QueueEnabled {
        return nil
    }
    maxConcurrent := cfg.Config.Routing.LocalPriority.MaxConcurrent
    if maxConcurrent <= 0 {
        maxConcurrent = 8
    }
    q := newSlotQueue(maxConcurrent)
    slog.Info("local slot wait-queue built",
        "mode", "local",
        "max_concurrent", maxConcurrent,
        "queue_timeout", cfg.Config.Routing.LocalPriority.QueueTimeout)
    return q
}

// queueStateString renders a localQueue for the RR6 hot-reload transition
// log: "disabled" (nil) or "cap=N" so an operator sees a queue flip or
// capacity change explicitly rather than a generic "config applied".
func queueStateString(q *slotQueue) string {
    if q == nil {
        return "disabled"
    }
    return fmt.Sprintf("cap=%d", cap(q.sem))
}

func (e *Engine) SetClusterSelector(cs ClusterSelector) {
    e.inFlightMu.Lock()
    defer e.inFlightMu.Unlock()
    e.cluster = cs
    slog.Info("cluster selector wired to router engine")
}

// SetIntentClassifier wires a D4 semantic intent classifier (issue #22).
// When nil or NoopClassifier, the semantic layer is a no-op and the existing
// P0-P7 rule chain decides routing unchanged.
func (e *Engine) SetIntentClassifier(c IntentClassifier) {
    e.inFlightMu.Lock()
    defer e.inFlightMu.Unlock()
    e.classifier = c
    slog.Info("intent classifier wired to router engine")
}

// SetHeuristicClassifier wires the in-process sub-ms heuristic intent
// classifier (latency lever for <20ms gateway overhead, replaces the sync LLM
// classifier on the code path). When nil, the heuristic layer is a no-op and
// routing falls through to the LLM classifier (if enabled) then the rule chain.
// Safe to call on hot-reload — guarded by inFlightMu like the LLM one.
func (e *Engine) SetHeuristicClassifier(c IntentClassifier) {
    e.inFlightMu.Lock()
    defer e.inFlightMu.Unlock()
    e.heuristicClassifier = c
    if c == nil {
        slog.Info("heuristic classifier disabled (nil), routing falls through to classifier/rule chain")
    } else {
        slog.Info("heuristic classifier wired to router engine")
    }
}

// SetAdapterLookup wires the read-only LoRA adapter index (Stream D) used for
// best-effort code_adapter validation on the heuristic code path. nil = no
// index, validation skipped (the index may legitimately be absent until the
// first refresh lands). Safe to call on hot-reload.
func (e *Engine) SetAdapterLookup(a AdapterLookup) {
    e.inFlightMu.Lock()
    defer e.inFlightMu.Unlock()
    e.adapterLookup = a
    if a == nil {
        slog.Info("adapter lookup disabled (nil), code_adapter validation skipped")
    } else {
        slog.Info("adapter lookup wired to router engine")
    }
}

func (e *Engine) UpdateConfig(cfg *config.ConfigSnapshot) {
    e.inFlightMu.Lock()
    defer e.inFlightMu.Unlock()
    e.cfg = cfg
    if e.canaryRollback != nil {
        e.canaryRollback.UpdateConfig(cfg.Config.Routing.CanaryRollback)
    }
    slog.Info("router engine config updated", "version", cfg.Version)
}

func (e *Engine) DrainAndApply(cfg *config.ConfigSnapshot) {
    drainTimeout := cfg.Config.HotReload.BreakerDrainTimeout
    if drainTimeout == 0 {
        drainTimeout = 10 * time.Second
    }

    // Phase 1: Drain - wait for in-flight requests to drop. localInFlight is a
    // func callback; snapshot the (stable-during-drain) pointer under
    // inFlightMu.RLock once so the loop does not re-acquire per poll.
    e.inFlightMu.RLock()
    inFlightFn := e.localInFlight
    oldLocalQueue := e.localQueue
    oldTierQueue := e.tierQueue
    oldFairQueue := e.fairQueue
    e.inFlightMu.RUnlock()
    // B8 (audit): drain previously watched only the in-flight count — with
    // in-flight==0 but queued waiters on localQueue/tierQueue, the queues were
    // swapped out from under waiting requests, which then only escaped via
    // their own timeout. Also fixes C3: one inFlightFn() call per iteration
    // instead of two (the old log could report a different value than the
    // condition checked).
    queueWaiters := func() int {
        total := 0
        if oldLocalQueue != nil {
            total += oldLocalQueue.Waiters()
        }
        if oldTierQueue != nil {
            for _, n := range oldTierQueue.Waiters() {
                total += n
            }
        }
        if oldFairQueue != nil {
            total += oldFairQueue.WaiterCount()
        }
        return total
    }
    deadline := time.Now().Add(drainTimeout)
    for time.Now().Before(deadline) {
        inFlight := inFlightFn()
        waiters := queueWaiters()
        if inFlight == 0 && waiters == 0 {
            slog.Info("drain complete: no in-flight requests or queued waiters")
            break
        }
        slog.Info("draining: waiting for in-flight requests", "in_flight", inFlight, "queue_waiters", waiters)
        time.Sleep(200 * time.Millisecond)
    }
    remainingInFlight := inFlightFn()
    remainingWaiters := queueWaiters()
    if remainingInFlight > 0 || remainingWaiters > 0 {
        slog.Warn("drain timeout: in-flight requests or queued waiters remain",
            "in_flight", remainingInFlight, "queue_waiters", remainingWaiters)
    }

    // Phase 2: Apply — split across two SEPARATE lock windows (E8: never hold
    // inFlightMu and breakerMu simultaneously). The cfg pointer + the
    // localQueue (both inFlightMu-owned) swap first; the breaker maps
    // (breakerMu-owned) swap second. cfg is the function param so breaker
    // construction reads the param, not the field — no cross-lock read.
    e.inFlightMu.Lock()
    e.cfg = cfg
    oldQueueState := queueStateString(e.localQueue)
    e.localQueue = buildLocalQueue(cfg)
    newQueueState := queueStateString(e.localQueue)
    // #159 RR6 parity: rebuild the tier queue on hot-reload so a tier_queue
    // toggle is not a silent no-op (same contract as localQueue above).
    oldTierEnabled := e.tierQueue != nil
    e.tierQueue = buildTierQueue(cfg)
    newTierEnabled := e.tierQueue != nil
    oldFairEnabled := e.fairQueue != nil
    e.fairQueue = buildFairQueue(cfg)
    newFairEnabled := e.fairQueue != nil
    e.inFlightMu.Unlock()
    if e.canaryRollback != nil {
        e.canaryRollback.UpdateConfig(cfg.Config.Routing.CanaryRollback)
    }
    if oldQueueState != newQueueState {
        slog.Info("config applied: local queue rebuilt", "version", cfg.Version, "before", oldQueueState, "after", newQueueState)
    }
    if oldTierEnabled != newTierEnabled {
        slog.Info("config applied: tier queue rebuilt", "version", cfg.Version, "before_enabled", oldTierEnabled, "after_enabled", newTierEnabled)
    }

    if oldFairEnabled != newFairEnabled {
        slog.Info("config applied: fair queue rebuilt", "version", cfg.Version, "before_enabled", oldFairEnabled, "after_enabled", newFairEnabled)
    }
    if oldFairQueue != nil && oldFairQueue != e.fairQueue {
        if err := oldFairQueue.Close(); err != nil {
            slog.Error("closing replaced fair dispatch queue failed", "error", err)
        } else {
            slog.Info("replaced fair dispatch queue closed")
        }
    }

    // EI3: inherit the OLD breakers' trip state onto the NEW ones. Without
    // inheritance, a hot-reload swaps e.breakers for brand-new closed breakers
    // — an already-open (failing) backend looks healthy to the new breaker, so
    // requests keep hitting it until the new breaker re-accumulates enough
    // failures to trip again. A concurrent RecordFailure landing on the old
    // breaker (GC'd post-swap) was the original race; inheriting state means the
    // new breaker opens immediately and the operator sees WHY (tripReason),
    // not a blank "config applied". Snapshot under breakerMu.Lock BEFORE the
    // swap so the snapshot+swap is atomic w.r.t. concurrent breaker reads.
    e.breakerMu.Lock()
    inheritedLocal := snapshotBreakerLocked(e.breakers, "local")
    inheritedCloud := snapshotBreakerLocked(e.breakers, "cloud")
    inheritedCluster := snapshotBreakerLocked(e.breakers, "cluster")
    inheritedNodes := make(map[string]BreakerSnapshot, len(e.nodeBreakers))
    for nodeID := range e.nodeBreakers {
        inheritedNodes[nodeID] = snapshotBreakerLocked(e.nodeBreakers, nodeID)
    }
    // #577: same backend tagging on the hot-reload rebuild.
    e.breakers = map[string]*CircuitBreaker{
        "local":   newNamedBreaker("local", cfg.Config.Routing.CircuitBreaker),
        "cloud":   newNamedBreaker("cloud", cfg.Config.Routing.CircuitBreaker),
        "cluster": newNamedBreaker("cluster", cfg.Config.Routing.CircuitBreaker),
    }
    e.breakers["local"].InheritSnapshot(inheritedLocal)
    e.breakers["cloud"].InheritSnapshot(inheritedCloud)
    e.breakers["cluster"].InheritSnapshot(inheritedCluster)
    // RR5: per-node breakers rebuilt fresh (lazy-recreated on next access via
    // nodeBreakerLocked) but inherit prior trip state so a known-bad node is
    // still seen as bad right after reload, not rediscovered by failure.
    e.nodeBreakers = make(map[string]*CircuitBreaker, len(inheritedNodes))
    for nodeID, snap := range inheritedNodes {
        nb := newNamedBreaker("node:"+nodeID, cfg.Config.Routing.CircuitBreaker)
        nb.InheritSnapshot(snap)
        e.nodeBreakers[nodeID] = nb
    }
    e.breakerMu.Unlock()
    slog.Info("config applied: circuit breakers rebuilt", "version", cfg.Version)

    // Phase 3: Warmup (B7 audit) — only HALF-OPEN the local breaker when the
    // inherited snapshot was OPEN (a tripped breaker gets a fast-path probe
    // after reload). Resetting unconditionally whitewashed a healthy CLOSED
    // breaker mid-failure-accumulation on every hot reload: state forced to
    // half_open and failureCount zeroed, erasing exactly the evidence that was
    // about to trip it. InheritSnapshot skips StateClosed, so a healthy local
    // stays closed here.
    e.breakerMu.RLock()
    if b, ok := e.breakers["local"]; ok && b.Snapshot().State == StateOpen {
        b.ResetToHalfOpen()
        slog.Info("warmup started: open local breaker set to half_open for probe")
    }
    e.breakerMu.RUnlock()
}

func (e *Engine) SetLocalReady(ready bool) {
    e.inFlightMu.Lock()
    defer e.inFlightMu.Unlock()
    e.localReady = ready
}

// SetCloudEmbeddingCapable wires the pool-reported cloud embedding/rerank
// capability (#750). main.go calls this after BuildProviders and on reload;
// false (engine default) = no cloud backend known to serve embeddings, so
// embedding/rerank diverts reject with 429 instead of routing to an
// anthropic-protocol adapter that errors.
func (e *Engine) SetCloudEmbeddingCapable(capable bool) {
    e.inFlightMu.Lock()
    defer e.inFlightMu.Unlock()
    e.cloudEmbeddingCapable = capable
}

// cloudEmbeddingOK reports the pool-wired cloud embedding/rerank capability.
func (e *Engine) cloudEmbeddingOK() bool {
    e.inFlightMu.RLock()
    defer e.inFlightMu.RUnlock()
    return e.cloudEmbeddingCapable
}

// SetGovernorOffload (#952): wires the tier-aware LAN-offload divert hook.
// Called by main.go only when governor.lan_gpu is enabled; nil (default) is
// a no-op. The hook runs after the mode fast-path so explicit routing.mode
// keeps absolute authority.
func (e *Engine) SetGovernorOffload(fn func(req *RouteRequest) *RouteDecision) {
    e.inFlightMu.Lock()
    defer e.inFlightMu.Unlock()
    e.governorOffload = fn
}

func (e *Engine) SetLocalInFlight(fn func() int64) {
    e.inFlightMu.Lock()
    defer e.inFlightMu.Unlock()
    if fn == nil {
        // A7 (audit): wiring nil would put a nil func in routeSnapshot and
        // panic at the next Decide; fall back to a no-op instead.
        fn = func() int64 { return 0 }
    }
    e.localInFlight = fn
}

// LocalInFlight exposes the local backend in-flight count for observability
// (#96 in_flight_requests gauge). Returns 0 before SetLocalInFlight is wired.
func (e *Engine) LocalInFlight() int64 {
    e.inFlightMu.RLock()
    fn := e.localInFlight
    e.inFlightMu.RUnlock()
    if fn == nil {
        return 0
    }
    return fn()
}

// LocalQueue exposes the opt-in local wait-queue (#102 ADR-001 sub-task 3).
// Returns nil when the queue is disabled (hybrid/cloud mode, or mode=local
// without queue_enabled) — callers MUST nil-check before Acquire. The handler
// (not the engine) calls Acquire before forwarding to keep the engine pure.
func (e *Engine) LocalQueue() *slotQueue {
    e.inFlightMu.RLock()
    defer e.inFlightMu.RUnlock()
    return e.localQueue
}

// LocalTierQueue exposes the #159 opt-in 3-tier priority queue. Returns nil
// when disabled — callers MUST nil-check. The handler prefers this over
// LocalQueue when set so a #159-enabled deployment gets tiered admission.
func (e *Engine) LocalTierQueue() *TierQueue {
    e.inFlightMu.RLock()
    defer e.inFlightMu.RUnlock()
    return e.tierQueue
}

func (e *Engine) LocalFairQueue() *fairQueue {
    e.inFlightMu.RLock()
    defer e.inFlightMu.RUnlock()
    return e.fairQueue
}

func (e *Engine) LocalFairDispatchEnforced() bool {
    e.inFlightMu.RLock()
    defer e.inFlightMu.RUnlock()
    return e.fairQueue != nil && e.fairQueue.mode == "enforced"
}

// Shutdown releases engine-owned background goroutines. B9: the session
// affinity evict loop is a long-lived worker launched in NewSessionAffinity;
// without an explicit Stop it survives process exit as a dangling goroutine
// (matters under graceful shutdown / config-reload test harnesses that reuse
// the engine). Called from cmd/gateway/main.go after srv.Shutdown + discovery
// stop, mirroring the F7 shutdown order.
func (e *Engine) Shutdown() {
    e.affinityMu.RLock()
    sa := e.sessionAffinity
    e.affinityMu.RUnlock()
    if sa != nil {
        sa.Stop()
    }
    e.inFlightMu.Lock()
    fairQueue := e.fairQueue
    e.fairQueue = nil
    e.inFlightMu.Unlock()
    if fairQueue != nil {
        if err := fairQueue.Close(); err != nil {
            slog.Error("closing fair dispatch queue during shutdown failed", "error", err)
        }
    }
    slog.Info("router engine shutdown complete")
}

// QueueTimeout returns the configured wait budget for the local queue. Read
// from the live config snapshot so hot-reload can tune it without rebuilding
// the engine. Falls back to 5s when unset.
func (e *Engine) QueueTimeout() time.Duration {
    e.inFlightMu.RLock()
    cfg := e.cfg
    e.inFlightMu.RUnlock()
    t := cfg.Config.Routing.LocalPriority.QueueTimeout
    if t <= 0 {
        return 5 * time.Second
    }
    return t
}

func (e *Engine) SetLocalProviderAvailable(available bool) {
    e.inFlightMu.Lock()
    e.localProviderReady = available
    e.inFlightMu.Unlock()
}

func (e *Engine) SetLocalModels(fn func() map[string]bool) {
    e.inFlightMu.Lock()
    defer e.inFlightMu.Unlock()
    if fn == nil {
        // A7 (audit): nil wiring panics routeSnapshot consumers (P0.2/P5/P6
        // read snap.localModels() unconditionally); store a no-op instead.
        fn = func() map[string]bool { return nil }
    }
    e.localModels = fn
}

// IsLocalModel reports whether a model id is currently served by a local
// backend (mlx / model-hub), per the ModelSet wiring fed by main.go.
// #486 model-policy privacy_mode=local_only consults this at resolution
// time. Unwired engine (nil fn or empty set) reports false for everything —
// a local_only pin then resolves to nothing rather than leaking a cloud
// model.
func (e *Engine) IsLocalModel(id string) bool {
    if id == "" || e == nil {
        return false
    }
    e.inFlightMu.RLock()
    fn := e.localModels
    e.inFlightMu.RUnlock()
    if fn == nil {
        return false
    }
    return fn()[id]
}

// AdmitLocalPin isolates a configured secondary engine from the default breaker.
func (e *Engine) AdmitLocalPin(name string, cfg config.CircuitBreakerConfig) bool {
    e.breakerMu.Lock()
    defer e.breakerMu.Unlock()
    key := "local:" + name
    if e.breakers[key] == nil {
        e.breakers[key] = newNamedBreaker(key, cfg)
    }
    return e.breakers[key].Admit()
}

func (e *Engine) CircuitBreakerState(backend string) CircuitBreakerState {
    e.breakerMu.RLock()
    defer e.breakerMu.RUnlock()
    if b, ok := e.breakers[backend]; ok {
        return b.State()
    }
    return StateOpen
}

// PublishBreakerStates pushes every breaker's current state to the Prometheus
// circuit_breaker_state gauge (#96). Catches lazy half_open transitions
// (open->half_open happens on State() read after Timeout, not at a call site)
// that the per-transition publishes in RecordSuccess/RecordFailure/Trip miss.
func (e *Engine) PublishBreakerStates() {
    e.breakerMu.RLock()
    backends := make([]string, 0, len(e.breakers))
    for backend := range e.breakers {
        backends = append(backends, backend)
    }
    nodeIDs := make([]string, 0, len(e.nodeBreakers))
    for nodeID := range e.nodeBreakers {
        nodeIDs = append(nodeIDs, nodeID)
    }
    e.breakerMu.RUnlock()
    for _, backend := range backends {
        observability.UpdateCircuitBreakerState(backend, int(e.CircuitBreakerState(backend)))
    }
    // RR5: also publish per-node breaker states so /metrics surfaces an
    // individual node tripping without it being hidden inside the aggregate.
    for _, nodeID := range nodeIDs {
        observability.UpdateCircuitBreakerState("node:"+nodeID, int(e.NodeBreakerState(nodeID)))
    }
}

// RecordAffinity records a space_id→provider binding. sessionAffinity has its
// OWN internal lock (SessionAffinity.mu), so the only Engine state read here
// is the pointer itself — snapshot it under affinityMu (leaf lock, never
// nested) then call sa.Record() lock-free relative to the engine.
func (e *Engine) RecordAffinity(spaceID, providerName string) {
    e.affinityMu.RLock()
    sa := e.sessionAffinity
    e.affinityMu.RUnlock()
    if sa != nil {
        sa.Record(spaceID, providerName)
    }
}

func (e *Engine) RecordSuccess(backend string) {
    // B4 (audit): complete the Record under breakerMu.RLock. The old
    // find-then-Record window let DrainAndApply swap the breaker map between
    // the two steps, landing the record on the discarded breaker — the state
    // transition (and the R8/observer notifications) were silently lost.
    // CircuitBreaker has its own lock, so nesting breaker.mu inside
    // breakerMu.RLock is safe (same order the decideLocked reads already use).
    var state CircuitBreakerState
    found := false
    e.breakerMu.RLock()
    if b, ok := e.breakers[backend]; ok {
        b.RecordSuccess()
        state = b.State()
        found = true
    }
    e.breakerMu.RUnlock()
    if found {
        // Publish resulting state to Prometheus (#96): half_open->closed is a
        // real transition the /metrics gauge must reflect.
        observability.UpdateCircuitBreakerState(backend, int(state))
    }
}

// ReleaseProbe (#568) clears a half-open probe reservation without counting
// an outcome. A request admitted as the probe at dispatch whose dispatch then
// diverted (RR4 slot-full, multimodal refusal) or was aborted by a client
// disconnect never pairs with RecordSuccess/RecordFailure — the slot would
// stay consumed until the probe window expired, starving recovery.
func (e *Engine) ReleaseProbe(backend string) {
    e.breakerMu.RLock()
    if b, ok := e.breakers[backend]; ok {
        b.ReleaseProbe()
    }
    e.breakerMu.RUnlock()
}

// ProbeFirstByte (#763) notifies the backend breaker that the admitted
// half-open probe produced its first forwarded stream chunk. Closing on first
// byte (instead of at probe completion) stops long streaming generations from
// starving recovery; no-op unless the breaker is half-open with a probe
// in flight.
func (e *Engine) ProbeFirstByte(backend string) {
    var state CircuitBreakerState
    found := false
    e.breakerMu.RLock()
    if b, ok := e.breakers[backend]; ok {
        b.RecordProbeFirstByte()
        state = b.State()
        found = true
    }
    e.breakerMu.RUnlock()
    if found {
        observability.UpdateCircuitBreakerState(backend, int(state))
    }
}

func (e *Engine) RecordFailure(backend string) {
    // B4 (audit): Record under breakerMu.RLock (see RecordSuccess).
    var state CircuitBreakerState
    found := false
    e.breakerMu.RLock()
    if b, ok := e.breakers[backend]; ok {
        b.RecordFailure()
        state = b.State()
        found = true
    }
    e.breakerMu.RUnlock()
    if found {
        // Publish resulting state to Prometheus (#96): closed->open on failure
        // threshold must reflect on the gauge, not stay 0.
        observability.UpdateCircuitBreakerState(backend, int(state))
        if state == StateOpen {
            // RecordFailure opened the breaker — count the implicit trip so the
            // trips counter reflects all open transitions, not just force-Trip.
            observability.RecordCircuitBreakerTrip(backend, "failure_threshold")
            e.recordTripEvent(backend, "failure_threshold")
        }
    }
}

// nodeBreakerLocked returns the per-node circuit breaker for nodeID, creating
// it lazily under breakerMu (RR5). Caller MUST hold e.breakerMu (or use the
// public record/nodeState helpers that lock internally).
func (e *Engine) nodeBreakerLocked(nodeID string, cbCfg config.CircuitBreakerConfig) *CircuitBreaker {
    b, ok := e.nodeBreakers[nodeID]
    if !ok {
        b = newNamedBreaker("node:"+nodeID, cbCfg)
        e.nodeBreakers[nodeID] = b
    }
    return b
}

// snapshotBreakerLocked returns the trip-state snapshot of the breaker keyed by
// k in m, or a zero (StateClosed) snapshot if absent. Used by DrainAndApply
// (EI3) to capture prior trip state before swapping the breaker map. Caller
// MUST hold e.breakerMu so the map read + breaker snapshot are atomic w.r.t.
// the swap.
func snapshotBreakerLocked(m map[string]*CircuitBreaker, k string) BreakerSnapshot {
    if b, ok := m[k]; ok {
        return b.Snapshot()
    }
    return BreakerSnapshot{}
}

// RecordNodeSuccess records a success on the per-node breaker for nodeID (RR5).
// Used instead of RecordSuccess("cluster") when a request was served by a
// specific cluster node, so one node's failures never accumulate into the
// shared cluster breaker. No-op for empty nodeID.
//
// E8: reads cfg (inFlightMu) + cluster (inFlightMu) in a SEPARATE window from
// the breaker lazy-create (breakerMu) — never holds both at once.
func (e *Engine) RecordNodeSuccess(nodeID string) {
    if nodeID == "" {
        return
    }
    e.inFlightMu.RLock()
    cbCfg := e.cfg.Config.Routing.CircuitBreaker
    cluster := e.cluster
    e.inFlightMu.RUnlock()
    // B4 (audit): lazy-create + prevState read + Record under ONE breakerMu
    // hold — the old unlock-between-steps window let DrainAndApply swap the
    // nodeBreakers map, losing the record and the R8 recovery notification.
    e.breakerMu.Lock()
    b := e.nodeBreakerLocked(nodeID, cbCfg)
    prevState := b.State()
    b.RecordSuccess()
    state := b.State()
    e.breakerMu.Unlock()
    observability.UpdateCircuitBreakerState("node:"+nodeID, int(state))
    // R8: when the breaker recovers to closed (half_open→closed, or open→closed
    // on a successful half-open probe), push the recovery into Discovery so the
    // node is selectable again. Only push on a real transition (prev != closed)
    // so a steady-state success does not spam MarkNodeBreakerClosed.
    if state == StateClosed && prevState != StateClosed && cluster != nil {
        cluster.MarkNodeBreakerClosed(nodeID)
    }
}

// RecordNodeFailure records a failure on the per-node breaker for nodeID (RR5).
// When the node's breaker opens, tryCluster* bypasses it (the node trips
// itself; healthy nodes keep serving). No-op for empty nodeID.
//
// E8: reads cfg (inFlightMu) + cluster (inFlightMu) in a SEPARATE window from
// the breaker lazy-create (breakerMu) — never holds both at once.
func (e *Engine) RecordNodeFailure(nodeID string) {
    if nodeID == "" {
        return
    }
    e.inFlightMu.RLock()
    cbCfg := e.cfg.Config.Routing.CircuitBreaker
    cluster := e.cluster
    e.inFlightMu.RUnlock()
    // B4 (audit): lazy-create + Record under ONE breakerMu hold (see
    // RecordNodeSuccess).
    e.breakerMu.Lock()
    b := e.nodeBreakerLocked(nodeID, cbCfg)
    b.RecordFailure()
    state := b.State()
    e.breakerMu.Unlock()
    observability.UpdateCircuitBreakerState("node:"+nodeID, int(state))
    if state == StateOpen {
        slog.Warn("per-node circuit breaker opened", "node_id", nodeID)
        observability.RecordCircuitBreakerTrip("node:"+nodeID, "failure_threshold")
        // R8: push the open transition into Discovery so it marks the node
        // breaker-bypassed (not selectable). This makes Discovery the single
        // source of truth for routability — the post-hoc NodeBreakerOpen
        // bypass in tryCluster* is now belt-and-suspenders, not the primary
        // gate, so Discovery.Status() and the router can never disagree.
        if cluster != nil {
            cluster.MarkNodeBreakerOpen(nodeID)
        }
    }
}

// NodeBreakerOpen reports whether the per-node breaker for nodeID is open (RR5).
// tryCluster* consults this to bypass a tripped node instead of poisoning the
// whole cluster. False for unknown/empty nodeID (no failures recorded yet).
func (e *Engine) NodeBreakerOpen(nodeID string) bool {
    if nodeID == "" {
        return false
    }
    e.breakerMu.RLock()
    defer e.breakerMu.RUnlock()
    return e.nodeBreakerOpenLocked(nodeID)
}

// nodeBreakerOpenLocked is the lock-free inner of NodeBreakerOpen (R1 audit
// fix). The caller MUST hold e.breakerMu (RLock is fine): tryClusterLocked and
// tryClusterByPlatformLocked already run under breakerMu.RLock via
// decideLocked, so re-taking it inside NodeBreakerOpen was a redundant nested
// RLock — not a self-deadlock (Go allows recursive RLock), but it widened the
// reader's critical section unnecessarily and gave every pending writer a
// longer wait. Reading the map under the caller's existing lock keeps the
// snapshot consistent while shortening the held window.
func (e *Engine) nodeBreakerOpenLocked(nodeID string) bool {
    if nodeID == "" {
        return false
    }
    b, ok := e.nodeBreakers[nodeID]
    if !ok {
        return false
    }
    return b.State() == StateOpen
}

// NodeBreakerState returns the per-node breaker's state (RR5). Used by
// PublishBreakerStates to push each node's state to the /metrics gauge.
// StateClosed for unknown/empty nodeID (no failures recorded yet).
func (e *Engine) NodeBreakerState(nodeID string) CircuitBreakerState {
    if nodeID == "" {
        return StateClosed
    }
    e.breakerMu.RLock()
    b, ok := e.nodeBreakers[nodeID]
    e.breakerMu.RUnlock()
    if !ok {
        return StateClosed
    }
    return b.State()
}

func (e *Engine) Trip(backend, reason string) {
    // B4 (audit): Trip under breakerMu.RLock (see RecordSuccess).
    found := false
    e.breakerMu.RLock()
    if b, ok := e.breakers[backend]; ok {
        b.Trip(reason)
        found = true
    }
    e.breakerMu.RUnlock()
    if found {
        slog.Warn("circuit breaker tripped", "backend", backend, "reason", reason)
        observability.RecordCircuitBreakerTrip(backend, reason)
        observability.UpdateCircuitBreakerState(backend, int(StateOpen))
        e.recordTripEvent(backend, reason)
    }
}

// recordTripEvent publishes one breaker_tripped gateway event (P3b §15.1).
// Called outside breakerMu; nil hook = not wired.
func (e *Engine) recordTripEvent(backend, reason string) {
    if e.eventRecorder == nil {
        return
    }
    e.eventRecorder("warn", "breaker_tripped", map[string]any{
        "backend": backend, "reason": reason,
    })
}

// snapshotWiring captures every inFlightMu/affinityMu/hardwareMu-owned field
// Decide needs, returning a routeSnapshot. E8: the hot path takes this in ONE
// pass (inFlightMu.RLock for the wiring fields, plus the two leaf pointer
// reads) and RELEASES before acquiring breakerMu — the two engine locks are
// never held simultaneously. cfg comes from context (already decoupled from
// the mutex), not from the snapshot.
func (e *Engine) snapshotWiring() routeSnapshot {
    e.inFlightMu.RLock()
    snap := routeSnapshot{
        localReady:          e.localReady,
        localInFlight:       e.localInFlight,
        localModels:         e.localModels,
        localProviderReady: e.localProviderReady,
        classifier:          e.classifier,
        heuristicClassifier: e.heuristicClassifier,
        adapterLookup:       e.adapterLookup,
        cluster:             e.cluster,
        localQueue:          e.localQueue,
        governorOffload:     e.governorOffload,
    }
    e.inFlightMu.RUnlock()
    e.affinityMu.RLock()
    snap.sessionAffinity = e.sessionAffinity
    e.affinityMu.RUnlock()
    e.hardwareMu.RLock()
    snap.hwCollector = e.hwCollector
    e.hardwareMu.RUnlock()
    return snap
}

func (e *Engine) Decide(ctx context.Context, req *RouteRequest) *RouteDecision {
    started := time.Now()
    cfg := config.SnapshotFromContext(ctx)

    // B1: classify intent OUTSIDE any engine lock. The LLM classifier does a
    // blocking HTTP call with a 2s timeout; running it under a lock starves
    // every engine writer. E8: snapshot ALL wiring (classifiers + the rest)
    // under inFlightMu/leaf locks in one pass, release, run classification
    // lock-free, then take breakerMu for the dispatch. The IntentResult is
    // threaded back into decideLocked.
    snap := e.snapshotWiring()
    hwMetrics := hardware.HardwareMetrics{}
    if snap.hwCollector != nil {
        hwMetrics = snap.hwCollector.RouteMetricsForDecision()
    }
    intentResult := e.classifyIntentUnlocked(ctx, cfg, req, snap.classifier, snap.heuristicClassifier)

    // RFC-012 2b (#800): allowed backend set FIRST — privacy pin resolved
    // fresh per request (retries re-run the gate), receipt seeded with the
    // prefilter verdicts.
    pin := privacyFromCtx(ctx)
    set := resolveAllowedSet(ctx, pin, cfg)
    receipt := privacyReceiptSeed(pin, set)

    // L1 fix: collect trip reasons during RLock, apply Trip after unlock. E8:
    // decideLocked runs under breakerMu (breaker reads); wiring reads come
    // from the pre-captured snap, so breakerMu is the ONLY lock held here.
    var trips []string
    // #820: validate the tier hint once and mark the ctx — consumed by
    // tierHintDecision below and by rfcStagesDecision (local_preferred
    // suppresses the cloud-divert stages).
    if hint := normalizeTierHint(req.TierHint); hint != "" {
        ctx = WithTierHint(ctx, hint)
    }
    // #822: server-side hard-budget downgrade — force local when the
    // allowed set permits and the local breaker is not open; otherwise
    // fall through to the normal chain (the budget gate already decided
    // this is a warn-only/fallback case, never a reject).
    var budgetLocal *RouteDecision
    if req.ForceLocal != "" && e.CircuitBreakerState(string(LocalBackend)) != StateOpen {
        budgetLocal = &RouteDecision{Backend: LocalBackend, Reason: req.ForceLocal}
    }
    // #821: the trusted escalation channel outranks the tier hint — a
    // looping task must reach a stronger model even if the caller also
    // asked for local_preferred.
    escD := e.escalationDecision(ctx, cfg, req, set, &receipt)
    // #820: tier hint steering runs before the RFC stages — an explicit
    // cloud_required/advisor pin is the caller's own contract decision.
    tierD := tierHintDecision(cfg, req, set, tierHintFromCtx(ctx), &receipt)
    // #823: deadline-aware divert — an explicit latency contract from an
    // authenticated caller outranks the opportunistic congestion stages.
    deadlineD := e.deadlineDecision(cfg, req, set, &receipt)
    // #805: RFC-012 stages 2-4 run after the allowed-set gate and before
    // the legacy chain. A stage decision still passes through enforcePrivacy
    // (defense in depth — the stages already consult the allowed set).
    stageD, stageCtx := e.rfcStagesDecision(ctx, cfg, req, set, &receipt)
    ctx = stageCtx
    e.breakerMu.RLock()
    var decision *RouteDecision
    if budgetLocal != nil {
        decision = budgetLocal
    } else if escD != nil {
        decision = escD
    } else if tierD != nil {
        decision = tierD
    } else if deadlineD != nil {
        decision = deadlineD
    } else if stageD != nil {
        decision = stageD
    } else {
        decision = e.decideLocked(ctx, cfg, req, &trips, intentResult, snap, hwMetrics)
    }
    // #800: enforce the allowed set INSIDE the same RLock — the conversion
    // may need tryClusterLocked (breakerMu held) and must see the same
    // breaker state the chain just used.
    decision = e.enforcePrivacy(cfg, req, pin, decision, set, &receipt)
    e.breakerMu.RUnlock()

    // #836: canary sampling — only requests that already landed on the
    // local fusion-mlx backend are eligible (LoRA adapters hot-mount there
    // and mean nothing elsewhere). Runs after the privacy enforcement so a
    // diverted/rejected decision is never touched. The sticky key is the
    // cowork space id when present (P0.3 precedent); anonymous local
    // requests sample per-request only when share >= 1.
    if decision != nil && !decision.Rejected && decision.Backend == LocalBackend && decision.Adapter == "" {
        decision.Role = req.Role
        if cfg.Config.Routing.Canary.Enabled && e.canary != nil {
            if entry := e.canary.Entry(req.Model); entry != nil {
                decision.CanaryAdapter = entry.Adapter
            }
            if adapter, variant := e.canary.Apply(req.Model, req.SpaceID); adapter != "" {
                decision.Adapter = adapter
                decision.CanaryAdapter = adapter
                decision.Reason = "canary_" + variant
                decision.CanaryGroup = "canary"
                observability.CanaryRoutedTotal(req.Model, variant)
                slog.Info("canary adapter sampled",
                    "model", req.Model, "adapter", adapter, "variant", variant)
                if e.canaryRollback != nil {
                    roleDecision := e.canaryRollback.Apply(req.Model, req.Role, req.SpaceID)
                    if roleDecision.Group == "stable" {
                        decision.Adapter = ""
                        decision.CanaryGroup = "stable"
                        decision.CanaryGeneration = roleDecision.Generation
                        decision.Reason = "canary_rollback_" + roleDecision.Reason
                    } else if roleDecision.Group == "canary" {
                        decision.CanaryGeneration = roleDecision.Generation
                    }
                }
            } else if variant == "none" {
                roleControlled := false
                if e.canaryRollback != nil {
                    roleDecision := e.canaryRollback.Apply(req.Model, req.Role, req.SpaceID)
                    if roleDecision.Group != "legacy" {
                        decision.CanaryGroup = "stable"
                        decision.CanaryGeneration = roleDecision.Generation
                        decision.Reason = "canary_rollback_stable_control"
                        roleControlled = true
                    }
                }
                if req.SpaceID != "" || roleControlled {
                    decision.CanaryGroup = "stable"
                    observability.CanaryRoutedTotal(req.Model, "stable")
                }
            }
        }
    }
    // enforcePrivacy may have extended the receipt via the pointer (cluster
    // conversion + pick, or the reject shape) — adopt its version so the
    // close-out below appends to the full trail, not a stale slice.
    if len(decision.Receipt) > len(receipt) {
        receipt = decision.Receipt
    }

    // #800: close out the receipt — final pick + decision latency (excludes
    // model TTFT by construction: this is pre-dispatch) + pricing version.
    if decision == nil {
        return nil
    }
    priceVersion := cfg.Config.Pricing.PriceVersion
    if decision != nil && !decision.Rejected {
        receipt = append(receipt, ReceiptEntry{
            Candidate: string(decision.Backend),
            Verdict:   "picked",
            Reason:    decision.Reason,
        })
        if !backendPriced(cfg, decision) {
            receipt = append(receipt, ReceiptEntry{
                Candidate: string(decision.Backend),
                Verdict:   "unpriced",
                Reason:    "no pricing.rates entry — excluded from automatic cost comparison",
            })
        }
    }
    decision.Receipt = receipt
    decision.PriceVersion = priceVersion
    decision.Tier = tierForModel(cfg, req.Model)
    decision.EstCostUSD = estimatePickedCost(ctx, cfg, decision)
    decision.DecideMS = float64(time.Since(started).Nanoseconds()) / 1e6
    telemetrySource := hwMetrics.TelemetrySource
    if telemetrySource == "" {
        telemetrySource = hardware.TelemetrySourceHTTP
    }
    slog.Info("routing decision telemetry",
        "routing_reason", decision.Reason, "telemetry_source", telemetrySource)
    if ms := decision.DecideMS; ms > 50 {
        slog.Warn("routing decision latency above acceptance target",
            "decide_ms", ms, "reason", decision.Reason)
    }

    // #832: one structured routing-decision event to the fusion-event bus
    // (opt-in sink; nil = no-op). Fires after the full decision shape is
    // final (tier, adapter, cost, receipt) and before admission.
    e.emitRoutingEvent(ctx, req, decision)

    // Apply deferred trip calls outside read lock (use e.Trip for proper locking)
    for _, reason := range trips {
        e.Trip("local", reason)
    }

    // #535: decide-then-admit. The half-open single-probe reservation is
    // taken HERE — on a decision about to dispatch local — so the probe
    // always reaches the backend and always gets a Record* pairing (chat,
    // embedding, and rerank all funnel through recordOutcome). Requests the
    // chain diverts to cloud no longer consume the probe at P0, which under
    // sustained divert pressure pin-cycled the breaker open/half_open
    // forever. Denial reuses the #429 divert shape: local-exclusive models
    // reject 503, everything else falls to cluster then cloud. mode=local
    // skips the gate: the fast path overrides the breaker by design, and its
    // traffic is exactly what records the breaker back to closed.
    if decision != nil && !decision.Rejected && decision.Backend == LocalBackend &&
        cfg.Config.Routing.Mode != "local" {
        // breakerMu guards the e.breakers map itself (DrainAndApply rebuilds
        // it) — same read pattern as decideLocked. Admit()/tryClusterLocked
        // nest the per-breaker mutex inside, matching Record*/Trip order.
        e.breakerMu.RLock()
        defer e.breakerMu.RUnlock()
        if !e.breakers["local"].Admit() {
            snapBreaker := e.breakers["local"].Snapshot()
            slog.Warn("half-open probe admission denied at dispatch; diverting local decision",
                "model", req.Model,
                "planned_reason", decision.Reason,
                "breaker_state", snapBreaker.State.String(),
                "trip_reason", snapBreaker.TripReason,
            )
            observability.RecordHalfOpenProbeDenied("local", snapBreaker.State.String())
            if pinnedLocalRequest(cfg, req, snap) {
                detail, _ := json.Marshal(map[string]any{
                    "type":          "overloaded_error",
                    "model":         req.Model,
                    "breaker_state": snapBreaker.State.String(),
                    "trip_reason":   snapBreaker.TripReason,
                })
                rejectReason := "local_pinned_breaker_open"
                if localExclusiveDecision(cfg, req, snap) != nil {
                    rejectReason = "local_exclusive_model_breaker_open"
                }
                // #708: 429 + Retry-After, not a bare 503 — the single-probe
                // rule denies every concurrent caller while the probe runs, and
                // a plain 503 gives clients no backoff window, so they retry
                // immediately and deny-storm the half-open gate.
                // #936: pinned-local requests fail closed here too — the old
                // cloud divert silently served allowlist-pinned models from a
                // cloud provider while the recovery probe ran.
                return &RouteDecision{
                    Rejected:         true,
                    RejectStatus:     http.StatusTooManyRequests,
                    Reason:           rejectReason,
                    RejectDetail:     string(detail),
                    RejectRetryAfter: e.breakers["local"].RetryAfterSeconds(),
                }
            }
            if d := e.tryClusterLocked(cfg, req.Model, snap, reqIsChat(req)); d != nil {
                return d
            }
            // #750: cloud cannot rescue an embedding/rerank request when no
            // cloud backend serves those capabilities — the weighted cloud
            // strategy may pick an anthropic-protocol adapter that rejects
            // the request ("embeddings not supported"). Reject with 429 +
            // Retry-After so the caller backs off until the local breaker
            // closes (same semantics as #708).
            if (req.Type == RequestTypeEmbedding || req.Type == RequestTypeRerank) && !e.cloudEmbeddingOK() {
                detail, _ := json.Marshal(map[string]any{
                    "type":          "overloaded_error",
                    "model":         req.Model,
                    "breaker_state": snapBreaker.State.String(),
                    "trip_reason":   snapBreaker.TripReason,
                })
                return &RouteDecision{
                    Rejected:         true,
                    RejectStatus:     http.StatusTooManyRequests,
                    Reason:           "half_open_probe_busy_no_cloud_fallback",
                    RejectDetail:     string(detail),
                    RejectRetryAfter: e.breakers["local"].RetryAfterSeconds(),
                }
            }
            return &RouteDecision{Backend: CloudBackend, Reason: "half_open_probe_busy"}
        }
    }
    return decision
}

// modelAllowedByCloudList reports whether model is permitted to route to a
// cloud backend under routing.cloud_models (issue #265). Empty list = no
// restriction (historical hybrid behavior). Patterns follow the auth
// allowed_models convention: exact match, "*", or trailing "*" prefix match,
// case-insensitive.
func modelAllowedByCloudList(model string, patterns []string) bool {
    if len(patterns) == 0 {
        return true
    }
    modelLower := strings.ToLower(model)
    for _, pattern := range patterns {
        pLower := strings.ToLower(strings.TrimSpace(pattern))
        if pLower == "*" || pLower == modelLower {
            return true
        }
        if strings.HasSuffix(pLower, "*") && strings.HasPrefix(modelLower, pLower[:len(pLower)-1]) {
            return true
        }
    }
    return false
}

// ModelAllowedByCloudList is the exported wrapper over the P0.15
// cloud_models allowlist check, for server-layer callers that must apply
// the same guard outside the engine (qualified model locks, §13.2/AC17).
func ModelAllowedByCloudList(model string, patterns []string) bool {
    return modelAllowedByCloudList(model, patterns)
}

// localExclusiveDecision returns a force-local RouteDecision when req.Model is
// local-exclusive (in the local model set, not in routing.fallback.model_mapping),
// or nil when the model is cloud-routable / not in the local set. Hoisted to P0.2
// in #148 so hardware-overload heuristics (P1/P1.5/P2/P2.5) cannot divert a
// model that no cloud backend serves to a guaranteed 400.
func localExclusiveDecision(cfg *config.ConfigSnapshot, req *RouteRequest, snap routeSnapshot) *RouteDecision {
    localModels := snap.localModels()
    if localModels == nil || !localModels[req.Model] {
        return nil
    }
    mapping := cfg.Config.Routing.Fallback.ModelMapping
    if !cfg.Config.Routing.Fallback.Enabled || mapping == nil {
        slog.Info("local-exclusive model, forcing local",
            "model", req.Model,
            "reason", "model_mapping disabled, cloud cannot serve",
        )
        return &RouteDecision{Backend: LocalBackend, Reason: "local_exclusive_model"}
    }
    if _, mapped := mapping[req.Model]; !mapped {
        slog.Info("local-exclusive model, forcing local",
            "model", req.Model,
            "reason", "not in model_mapping, cloud cannot serve",
        )
        return &RouteDecision{Backend: LocalBackend, Reason: "local_exclusive_model"}
    }
    return nil
}

// pinnedLocalRequest (#936): true when the model or request is pinned to
// the local backend by policy — a cloud_models allowlist miss (P0.15), an
// explicit ForceLocal budget downgrade (#822), or local exclusivity (no
// cloud backend can serve the name, #429). Pinned requests must fail
// closed when the local breaker is down: diverting them to cloud silently
// served local-only workloads from a cloud provider (issue #936 — the
// fusion-eval fc-local arm measured cloud glm-5 instead of the local MLX
// stack). Silent predicate — no forcing logs, safe to call repeatedly.
func pinnedLocalRequest(cfg *config.ConfigSnapshot, req *RouteRequest, snap routeSnapshot) bool {
    if req.ForceLocal != "" {
        return true
    }
    if !modelAllowedByCloudList(req.Model, cfg.Config.Routing.CloudModels) {
        return true
    }
    localModels := snap.localModels()
    if localModels == nil || !localModels[req.Model] {
        return false
    }
    if !cfg.Config.Routing.Fallback.Enabled || cfg.Config.Routing.Fallback.ModelMapping == nil {
        return true
    }
    _, mapped := cfg.Config.Routing.Fallback.ModelMapping[req.Model]
    return !mapped
}

// modelsSupplyDecision implements P0.18: resolve a bare model through the
// models.supply priority list (plan §13.4). Returns nil when the model has
// no Supply entry or no entry is currently eligible — the caller falls
// through to the historical chain. A "miss" decision (all entries skipped,
// allow_cross_supply=false) is returned as a Rejected decision so the
// handler surfaces a clear error instead of an unlisted backend serving
// the name. Called under breakerMu.RLock — breaker reads are the same
// lock-free State() calls the affinity slot uses.
func (e *Engine) modelsSupplyDecision(cfg *config.ConfigSnapshot, model string, snap routeSnapshot) *RouteDecision {
    supply, ok := cfg.Config.Models.Supply[model]
    if !ok || len(supply) == 0 {
        return nil
    }
    for _, name := range supply {
        name = strings.TrimSpace(name)
        if name == "" {
            continue
        }
        if name == "fusion-mlx" {
            // Local slot: model must be in the local set and the local
            // breaker must not be open (an open breaker = DOWN local, not
            // an eligible supply — cloud remains the least-bad fallback).
            localModels := snap.localModels()
            if localModels != nil && localModels[model] && e.breakers["local"].State() != StateOpen && snap.localReady {
                return &RouteDecision{Backend: LocalBackend, Reason: "models_supply:fusion-mlx"}
            }
            slog.Info("models.supply local entry not eligible, trying next",
                "model", model, "backend", name)
            continue
        }
        // Cloud slot: entry must exist and be enabled in backends:, and
        // pass the cloud_models allowlist (P0.15 guard outranks supply).
        be, exists := cfg.Config.Backends[name]
        if !exists || !be.Enabled {
            slog.Info("models.supply cloud entry missing or disabled, trying next",
                "model", model, "backend", name)
            continue
        }
        if !modelAllowedByCloudList(model, cfg.Config.Routing.CloudModels) {
            slog.Info("models.supply cloud entry blocked by cloud_models allowlist, trying next",
                "model", model, "backend", name)
            continue
        }
        return &RouteDecision{Backend: CloudBackend, Reason: "models_supply:" + name, CloudTarget: name}
    }
    // All entries skipped. allow_cross_supply (default true) keeps the
    // historical chain; false makes the explicit list exclusive.
    if cfg.Config.Models.AllowCrossSupply != nil && !*cfg.Config.Models.AllowCrossSupply {
        slog.Warn("models.supply exhausted and allow_cross_supply=false, rejecting",
            "model", model, "supply", supply)
        return &RouteDecision{
            Backend:  CloudBackend,
            Reason:   "models_supply_miss",
            Rejected: true,
            RejectDetail: `{"error":{"message":"model has no eligible provider in models.supply (allow_cross_supply=false)","type":"invalid_request"}}`,
        }
    }
    slog.Info("models.supply exhausted, falling through to routing chain",
        "model", model, "supply", supply)
    return nil
}

// tryLocalClusterHALocked attempts multi-instance fusion-mlx HA routing for
// issue #150 Gap2. When cluster.ha_routing is enabled and a healthy cluster
// node on the mac platform (MacPlatformTag, default "mac") serves the model,
// it returns a ClusterBackend decision so the request load-balances across
// MLX peers instead of pinning to the single local upstream. Returns nil when
// HA routing is disabled, no healthy mac-platform node serves the model, or
// the cluster/shared breaker is open — the caller falls through to the rule
// chain unchanged. Reuses SelectNodeByModel (same health + slot-cap + per-node
// breaker gates as cloud-fallback cluster routing, #95/RR5/RR13). Called inside
// decideLocked under breakerMu.RLock — uses the lock-free breaker reads.
func (e *Engine) tryLocalClusterHALocked(cfg *config.ConfigSnapshot, model string, snap routeSnapshot) *RouteDecision {
    if !cfg.Config.Cluster.Enabled || !cfg.Config.Cluster.HARouting.Enabled {
        return nil
    }
    if snap.cluster == nil {
        return nil
    }
    tag := cfg.Config.Cluster.HARouting.MacPlatformTag
    if tag == "" {
        tag = "mac"
    }
    if snap.cluster.HealthyNodesByPlatform(tag) == 0 {
        return nil
    }
    if !e.breakers["cluster"].Admit() {
        slog.Debug("ha_routing: cluster breaker open or half-open probe busy, skipping mac-platform HA dispatch")
        return nil
    }
    strategy := cfg.Config.Cluster.LoadBalancer
    if strategy == "" {
        strategy = "least-connections"
    }
    // SelectNodeByModel already restricts to nodes whose model registry
    // contains `model` and whose slot cap is respected; combine with the mac
    // platform by filtering HealthyNodesByModel first (cheap count gate), then
    // let SelectNodeByModel pick among all healthy nodes (it re-checks
    // servesModel). A model served only by non-mac nodes returns nil here so
    // the request takes its normal local/cloud path.
    if snap.cluster.HealthyNodesByModel(model) == 0 {
        return nil
    }
    nodeID, err := snap.cluster.SelectNodeByModel(strategy, model, cfg.Config.Routing.LocalPriority.MaxConcurrent)
    if err != nil {
        slog.Debug("ha_routing: no mac-platform node serving model below slot cap, falling through",
            "model", model, "strategy", strategy, "error", err)
        return nil
    }
    // Confirm the selected node is on the mac platform; SelectNodeByModel does
    // not filter by platform, so a non-mac node could be picked when it also
    // serves the model. Only mac-platform peers count as local-class HA — a
    // cuda node serving a mac model is a cloud-class escape handled elsewhere.
    if platform := snap.cluster.NodePlatform(nodeID); platform != tag {
        slog.Debug("ha_routing: selected node not on mac platform, falling through",
            "node_id", nodeID, "platform", platform)
        return nil
    }
    // RR5: bypass a node whose per-node breaker is open (see tryClusterLocked).
    if e.nodeBreakerOpenLocked(nodeID) {
        slog.Info("ha_routing: mac-platform node breaker open, bypassing",
            "node_id", nodeID, "model", model)
        return nil
    }
    slog.Info("ha_routing: routing to mac-platform cluster peer",
        "node_id", nodeID, "model", model, "strategy", strategy)
    return &RouteDecision{Backend: ClusterBackend, Reason: "ha_routing:mac", NodeID: nodeID}
}

func (e *Engine) decideLocked(ctx context.Context, cfg *config.ConfigSnapshot, req *RouteRequest, trips *[]string, intent *IntentResult, snap routeSnapshot, hwMetrics hardware.HardwareMetrics) *RouteDecision {

    // Fast path: embedding/rerank request type routing
    switch req.Type {
    case RequestTypeEmbedding:
        return e.decideEmbeddingLocked(ctx, cfg, req.Model, snap)
    case RequestTypeRerank:
        return e.decideRerankLocked(ctx, cfg, req.Model, snap)
    }

    // Issue #195 / #20: laya-guard 403 short-circuit — MUST run before the
    // routing-mode switch. The mode switch (local/cloud/hybrid) returns early
    // for "local" mode (mode_local), which previously bypassed the guard check
    // in decideIntentLocked (reached only in hybrid mode). A blocked request
    // must never reach any backend regardless of routing mode. The classifier
    // sets _guard_blocked=true when a guard dimension exceeds threshold;
    // _guard_blocked is unset on fail-open (guard endpoint unavailable).
    if intent != nil && intent.Params != nil {
        if blocked, ok := intent.Params["_guard_blocked"]; ok && blocked == "true" {
            detail := intent.Params["_guard_detail"]
            slog.Info("laya guard rejected request before routing",
                "detail", detail, "mode", cfg.Config.Routing.Mode)
            return &RouteDecision{
                Backend:      LocalBackend,
                Reason:       "laya_guard_blocked",
                Rejected:     true,
                RejectDetail: detail,
            }
        }
    }

    // Mode fast-path: explicit routing mode overrides all other rules
    mode := cfg.Config.Routing.Mode
    switch mode {
    case "local":
        slog.Info("routing mode: local, forcing all requests to local backend")
        return &RouteDecision{Backend: LocalBackend, Reason: "mode_local"}
    case "cloud":
        if decision := e.tryClusterLocked(cfg, req.Model, snap, reqIsChat(req)); decision != nil {
            return decision
        }
        slog.Info("routing mode: cloud, forcing all requests to cloud backend")
        return &RouteDecision{Backend: CloudBackend, Reason: "mode_cloud"}
    case "hybrid":
        // fall through to existing priority-chain logic
    }

    // P0.7 (#952): governor tier-aware LAN GPU offload. Wired only when
    // governor.lan_gpu is enabled; runs after the mode fast-path (explicit
    // local/cloud modes keep absolute authority) and before the intent
    // layer so memory-pressure divert wins over semantic dispatch. The
    // closure in main.go consults the governor tier + LanCircuitBreaker and
    // returns nil when no divert applies.
    if snap.governorOffload != nil {
        if d := snap.governorOffload(req); d != nil {
            slog.Info("governor lan offload divert",
                "backend", d.Backend, "reason", d.Reason, "workload", req.Workload)
            return d
        }
    }

    // P-1: D4 semantic intent layer (issue #22/#23/#25). Runs before the
    // rule chain so semantic dispatch wins, with the rule chain as fallback.
    // Disabled by default (intent_classifier.enabled); NoopClassifier makes
    // this a no-op so existing P0-P7 behavior is unchanged.
    // B1: the intent classification itself (heuristic + LLM HTTP call) runs
    // lock-free in classifyIntentUnlocked before Decide takes the RLock; this
    // branch consumes the precomputed result and only does lock-protected
    // dispatch (tryCluster*Locked).
    if decision := e.decideIntentLocked(ctx, cfg, req, intent, snap); decision != nil {
        return decision
    }

    // P0: Circuit breaker check — local. Open-state gate only: the half-open
    // single-probe admission moved to the Decide tail (#535) so the probe is
    // reserved on a decision that actually dispatches local, not on the
    // first request to arrive (which the chain below may divert to cloud,
    // burning the probe window with no outcome ever recorded). IsOpen()
    // still drives the open->half_open transition on timeout.
    if e.breakers["local"].IsOpen() {
        // #429: a local-exclusive model has NO cloud backend that can serve
        // it — diverting it cloud on a tripped breaker produced a misleading
        // 400 ("Selected backend does not support image generation") in
        // under a second, hiding the real cause (MLX 507 admission
        // rejection). Reject with breaker state: honest, retryable.
        // #708: 429 + Retry-After instead of a bare 503 — Retry-After carries
        // the exact seconds until the open->half_open transition, so callers
        // back off instead of hammering a known-down backend.
        if pinnedLocalRequest(cfg, req, snap) {
            snapBreaker := e.breakers["local"].Snapshot()
            rejectReason := "local_pinned_breaker_open"
            logMsg := "local-pinned request rejected: local breaker open, fail closed instead of cloud fallback"
            if localExclusiveDecision(cfg, req, snap) != nil {
                rejectReason = "local_exclusive_model_breaker_open"
                logMsg = "local-exclusive model rejected: local breaker open, no cloud fallback can serve it"
            }
            detail, _ := json.Marshal(map[string]any{
                "type":          "overloaded_error",
                "model":         req.Model,
                "breaker_state": snapBreaker.State.String(),
                "trip_reason":   snapBreaker.TripReason,
            })
            slog.Warn(logMsg,
                "model", req.Model,
                "breaker_state", snapBreaker.State.String(),
                "trip_reason", snapBreaker.TripReason,
                "retry_after", e.breakers["local"].RetryAfterSeconds(),
            )
            return &RouteDecision{
                Rejected:         true,
                RejectStatus:     http.StatusTooManyRequests,
                Reason:           rejectReason,
                RejectDetail:     string(detail),
                RejectRetryAfter: e.breakers["local"].RetryAfterSeconds(),
            }
        }
        if decision := e.tryClusterLocked(cfg, req.Model, snap, reqIsChat(req)); decision != nil {
            return decision
        }
        return &RouteDecision{Backend: CloudBackend, Reason: "circuit_breaker_open"}
    }

    // P0.15: Cloud-model allowlist (issue #265). When routing.cloud_models is
    // non-empty, only models matching a listed pattern may route to a cloud
    // backend; everything else — local-set models, unknown names, empty model
    // (default-model backfill stays local) — is pinned to local fusion-mlx so
    // no heuristic below (P1/P1.5/P2/P2.5 memory, P4 token budget, P4.5
    // ratio, P6 availability) can hand a cloud-only-model name to an endpoint
    // that cannot serve it. Empty list = no restriction, historical behavior.
    // Like P0.2, the P0 breaker-open check stays upstream: a tripped local
    // backend is a DOWN local, and cloud remains the least-bad fallback even
    // for an allowlist miss.
    if !modelAllowedByCloudList(req.Model, cfg.Config.Routing.CloudModels) {
        // #757: an allowlist miss pins to local, but pinning an UNLOADED
        // model to local is a doomed route — fusion-mlx would start a fresh
        // multi-GB load on a possibly memory-pressured machine and the
        // request still cannot succeed in time. Fail fast instead: try a
        // cluster peer first (a peer's local set may carry the model), else
        // reject 404. Empty model keeps the default-model backfill (local)
        // exactly as before; an unwired or empty model set keeps the
        // historical local pin because availability is then unknown (cold
        // start / refresh failure must not 404 every allowlist-miss call).
        if req.Model != "" {
            if localModels := snap.localModels(); len(localModels) > 0 && !localModels[req.Model] {
                if decision := e.tryClusterLocked(cfg, req.Model, snap, reqIsChat(req)); decision != nil {
                    slog.Info("cloud_models allowlist miss, model unloaded locally, diverting to cluster peer",
                        "model", req.Model,
                        "config_version", cfg.Version,
                    )
                    return decision
                }
                slog.Warn("cloud_models allowlist miss on unloaded model, rejecting doomed local route",
                    "model", req.Model,
                    "config_version", cfg.Version,
                )
                return &RouteDecision{
                    Rejected:     true,
                    RejectStatus: http.StatusNotFound,
                    Reason:       "cloud_models_allowlist_miss_model_unavailable",
                    RejectDetail: fmt.Sprintf("model %q is not in the local model set and does not pass the cloud_models allowlist — load the model, clear the allowlist entry, or fix the requesting client's model id", req.Model),
                }
            }
        }
        slog.Info("cloud_models allowlist miss, forcing local",
            "model", req.Model,
            "config_version", cfg.Version,
        )
        return &RouteDecision{Backend: LocalBackend, Reason: "cloud_models_allowlist_miss"}
    }

    // P0.18: models.supply explicit ordering (plan §13.4). A bare model
    // with a Supply list resolves to the first ELIGIBLE entry — local
    // requires the model in the local set and a non-tripped breaker; cloud
    // requires an enabled backends entry and the cloud_models allowlist
    // (checked above, but restated per-entry for clarity of skips). No
    // eligible entry falls through to the chain below (or, with
    // allow_cross_supply=false, is rejected). Runs after P0.15 so the
    // allowlist guard outranks supply, and after P0 so a DOWN local still
    // loses its supply slot to cloud — a tripped local is not "eligible".
    if decision := e.modelsSupplyDecision(cfg, req.Model, snap); decision != nil {
        return decision
    }

    // P0.2: Local-exclusive model guard (issue #83, hoisted above P0.5/P1-P2.5
    // in #148). A model present in the local model set but absent from
    // routing.fallback.model_mapping is local-exclusive: NO cloud backend
    // serves it, so diverting it cloud on a hardware-overload heuristic
    // (P1 memory, P1.5 mlx-memory, P2 swap, P2.5 gpu-memory-low) produces a
    // guaranteed 400 ("Invalid model name ...") instead of a local answer.
    // #429: when local is breaker-TRIPPED, the P0 branch above now rejects
    // local-exclusive requests with 503 + breaker state instead of the old
    // "least-bad" cloud divert, whose 400 hid the real cause. The overload
    // heuristics below describe a BUSY local, not a DOWN one — and on a host
    // whose entire purpose is local inference (fusion-mlx loaded a 27B
    // model), GPU memory sits at ~100% by design, so P2.5 gpu_memory_low
    // fired every request and broke all local-exclusive routing. Hoisting
    // the guard here means a local-exclusive model is served locally
    // whenever local is not breaker-tripped, regardless of load. When
    // model_mapping is disabled or empty, every model in the local set is
    // treated as local-exclusive.
    if decision := localExclusiveDecision(cfg, req, snap); decision != nil {
        return decision
    }

    // P0.25: HA routing for multi-instance fusion-mlx (issue #150 Gap2). When
    // cluster.ha_routing.enabled and a healthy cluster node on the mac platform
    // serves req.Model, route to the cluster pool (health-weighted load
    // balancing via SelectNodeByModel) BEFORE the single-local-upstream path
    // below. This gives clients transparent failover across multiple MLX
    // instances (fusion-mlx#754): the CLI's pick_alive_mlx_base gets real
    // alternatives, and a failing/unloaded instance is bypassed by the
    // per-node health check + breaker (RR5/RR13). Default off (HARouting.Enabled
    // false) — a single-node deployment's behavior is unchanged. A nil return
    // falls through to the existing P0.3+ chain unchanged.
    if decision := e.tryLocalClusterHALocked(cfg, req.Model, snap); decision != nil {
        return decision
    }

    // P0.3: Session affinity — same space_id routes to same provider
    if req.SpaceID != "" && snap.sessionAffinity != nil {
        if providerName, ok := snap.sessionAffinity.Lookup(req.SpaceID); ok {
            slog.Info("session affinity hit", "space_id", req.SpaceID, "provider", providerName)
            switch providerName {
            case "fusion-mlx":
                if e.breakers["local"].State() != StateOpen && snap.localReady {
                    return &RouteDecision{Backend: LocalBackend, Reason: "session_affinity:local"}
                }
                slog.Warn("session affinity target unavailable (local breaker open or not ready), re-routing", "space_id", req.SpaceID)
            default:
                return &RouteDecision{Backend: CloudBackend, Reason: "session_affinity:" + providerName, CloudTarget: providerName}
            }
        }
    }

    // P0.5: Hardware metrics collection error
    if hwMetrics.CollectionError != nil && cfg.Config.Hardware.CollectionErrorProtection {
        slog.Error("hardware metrics collection error, refusing local routing",
            "error", hwMetrics.CollectionError)
        return e.cloudOrFallbackLocked(cfg, req, snap, &RouteDecision{Backend: CloudBackend, Reason: "metrics_collection_error"})
    }

    // #825: engine-signal admission (pressure CRITICAL / queue spill) runs
    // before P1 so the engine's own verdict outranks the host-level ratios.
    // Inert when routing.signals disabled or the gauges are absent.
    if decision := e.signalsAdmissionLocked(cfg, req, snap, &hwMetrics, trips); decision != nil {
        return decision
    }

    // #826: KV footprint hard admission — a request whose estimated KV
    // increment does not fit live headroom never reaches P1's ratio checks.
    if decision := e.admissionV2Locked(cfg, req, snap, &hwMetrics, budgetViewFromCtx(ctx)); decision != nil {
        return decision
    }

    // P1: System memory overload (#825: hysteresis-wrapped — the sticky
    // exit ratio keeps a signal oscillating inside the band from flapping).
    if e.systemMemoryOffload(hwMetrics.MemoryUsedRatio, cfg) {
        *trips = append(*trips, "memory_overload")
        return e.cloudOrFallbackLocked(cfg, req, snap, &RouteDecision{Backend: CloudBackend, Reason: "memory_overload"})
    }

    // P1.5: MLX memory overload (independent check). The denominator is the
    // GPU's allocated (wired) budget, not the instantaneous "in use" figure:
    // in-use collapses toward a few hundred MB on an idle machine, which made
    // a resident model's steady footprint look like a >ratio overload and
    // diverted every request to the cloud backend (see #501). #825:
    // hysteresis-wrapped like P1.
    if hwMetrics.MLXActiveMemory > 0 && hwMetrics.GPUAllocMemory > 0 {
        mlxRatio := float64(hwMetrics.MLXActiveMemory) / float64(hwMetrics.GPUAllocMemory)
        if e.mlxMemoryOffload(mlxRatio, cfg) {
            return e.cloudOrFallbackLocked(cfg, req, snap, &RouteDecision{Backend: CloudBackend, Reason: "mlx_memory_overload"})
        }
    }

    // P2: Swap page rate
    swapThreshold := cfg.Config.Routing.LocalPriority.SwapPageRateThreshold
    if hwMetrics.SwapPageInRate > swapThreshold || hwMetrics.SwapPageOutRate > swapThreshold {
        *trips = append(*trips, "swap_thrashing")
        return e.cloudOrFallbackLocked(cfg, req, snap, &RouteDecision{Backend: CloudBackend, Reason: "swap_thrashing"})
    }

    // P2.5: GPU memory low
    if hwMetrics.GPUAllocMemory > 0 && hwMetrics.GPUInUseMemory > 0 {
        gpuAvail := hwMetrics.GPUAllocMemory - hwMetrics.GPUInUseMemory
        if gpuAvail < uint64(float64(hwMetrics.GPUAllocMemory)*0.2) {
            return e.cloudOrFallbackLocked(cfg, req, snap, &RouteDecision{Backend: CloudBackend, Reason: "gpu_memory_low"})
        }
    }

    // P3: Local not ready
    if !snap.localReady {
        return e.cloudOrFallbackLocked(cfg, req, snap, &RouteDecision{Backend: CloudBackend, Reason: "local_not_ready"})
    }

    // P3.5: Local-exclusive model guard moved up to P0.2 (above the hardware
    // overload heuristics) in #148. The guard short-circuits to local before
    // P1/P1.5/P2/P2.5 can divert a local-exclusive model to a cloud that
    // would 400 it. Nothing to do here; see P0.2.

    // P4: Token budget exceeded
    budget, ok := tokenizer.BudgetFromContext(ctx)
    if !ok {
        slog.Warn("token budget not found in context, defaulting to cloud")
        return e.cloudOrLocalLocked(req, snap, &RouteDecision{Backend: CloudBackend, Reason: "token_budget_missing"})
    }
    // L4 fix: zero-token (empty prompt) should route local, not waste cloud quota
    if budget.InputTokens == 0 {
        slog.Debug("empty prompt, routing to local")
        return &RouteDecision{Backend: LocalBackend, Reason: "empty_prompt_local"}
    }

    // #805: the RFC 32-64K default-stay-local band suppresses the P3
    // token-budget divert — the RFC pins that context range to local by
    // default (only the escalation knee above the band leaves local).
    if budget.InputTokens > cfg.Config.Routing.TokenThreshold && !rfcStayLocalFromCtx(ctx) {
        decision := &RouteDecision{Backend: CloudBackend, Reason: "token_budget_exceeded"}
        if cfg.Config.Routing.TokenTiers.Enabled {
            decision.CloudTarget = resolveCloudByTier(budget, cfg.Config.Routing.TokenTiers)
            if decision.CloudTarget != "" {
                decision.Reason = "token_budget_exceeded:tier:" + decision.CloudTarget
                slog.Info("token tier matched",
                    "cloud_target", decision.CloudTarget,
                    "input_tokens", budget.InputTokens,
                    "total_budget", budget.TotalBudget,
                )
            }
        }
        return e.cloudOrLocalLocked(req, snap, decision)
    }

    // #826: request-prefix-hash affinity — repeated prompt heads converge
    // to local under NORMAL pressure (no space_id required).
    if decision := e.prefixAffinityV2Locked(cfg, req, &hwMetrics); decision != nil {
        return decision
    }

    // #825: prefix-cache affinity — a warm KV prefix under NORMAL pressure
    // beats the ratio heuristics below (the re-prefill is nearly free).
    // Skipped entirely when routing.signals disabled or hit rate cold.
    if decision := e.prefixAffinityLocked(cfg, req, &hwMetrics); decision != nil {
        return decision
    }

    // P4.5: Output/Input ratio routing
    // Skip the ratio check for tiny requests: with very few input tokens the
    // predicted-output/input ratio is statistically meaningless (e.g. 5/4=1.25
    // for a 4-token "say pong" prompt) and would misroute local-eligible
    // requests to cloud (issue #48). Guard with a minimum input-token floor.
    minInputTokens := cfg.Config.Routing.OutputInputRatioMinInputTokens
    if minInputTokens <= 0 {
        minInputTokens = defaultRatioMinInputTokens
    }
    if budget.InputTokens > 0 && budget.InputTokens < minInputTokens {
        slog.Info("output/input ratio skipped: input tokens below floor",
            "input_tokens", budget.InputTokens,
            "min_input_tokens", minInputTokens,
            "predict_output_tokens", budget.PredictOutputTokens,
        )
    } else if budget.InputTokens > 0 {
        ratio := float64(budget.PredictOutputTokens) / float64(budget.InputTokens)

        // P4.5a: RatioTiers — segment routing by ratio to different backends
        if cfg.Config.Routing.RatioTiers.Enabled && len(cfg.Config.Routing.RatioTiers.Rules) > 0 {
            target := resolveCloudByRatio(ratio, cfg.Config.Routing.RatioTiers)
            if target != "" {
                slog.Info("ratio tier matched, routing to cloud",
                    "ratio", fmt.Sprintf("%.2f", ratio),
                    "cloud_target", target,
                    "input_tokens", budget.InputTokens,
                    "predict_output_tokens", budget.PredictOutputTokens,
                )
                return e.cloudOrLocalLocked(req, snap, &RouteDecision{Backend: CloudBackend, Reason: "ratio_tier_matched", CloudTarget: target})
            }
        }

        // P4.5b: Fallback single threshold (when RatioTiers disabled)
        ratioThreshold := cfg.Config.Routing.OutputInputRatioThreshold
        if ratioThreshold > 0 && ratio > ratioThreshold {
            slog.Info("output/input ratio exceeded, routing to cloud",
                "ratio", fmt.Sprintf("%.2f", ratio),
                "threshold", fmt.Sprintf("%.2f", ratioThreshold),
                "input_tokens", budget.InputTokens,
                "predict_output_tokens", budget.PredictOutputTokens,
            )
            return e.cloudOrLocalLocked(req, snap, &RouteDecision{Backend: CloudBackend, Reason: "output_input_ratio_exceeded"})
        }
    }

    // P5: Concurrent limit (advisory early-shed — B2 / RR4).
    // This is a TOCTOU soft read: localInFlight is read here under RLock, but
    // the counter is incremented later in the adapter (fusion_mlx.go
    // tryInFlightAcquire) inside Chat/StreamChat/Embedding/Rerank, after
    // Decide returns. N concurrent Decide calls can each observe
    // inFlight == maxConcurrent-1 and all route local, overshooting by up to
    // N-1 before any of them increments the counter. RR4 closes that window:
    // the adapter's tryInFlightAcquire is now an atomic CAS hard cap — when
    // local is actually full it returns ErrLocalSlotFull and the handler
    // diverts the request to cloud (no breaker failure recorded). So this P5
    // read is now purely an advisory early-shed: it diverts to cluster/cloud
    // BEFORE reaching the adapter when local already LOOKS saturated, saving
    // a round-trip. Any overshoot that slips past P5 is caught and corrected
    // by the adapter CAS + cloud diversion. The opt-in slotQueue (#102
    // ADR-001, mode=local + queue_enabled) remains a separate handler-side
    // gate that blocks/queues instead of diverting.
    maxConcurrent := cfg.Config.Routing.LocalPriority.MaxConcurrent
    inFlightNow := snap.localInFlight()
    if maxConcurrent > 0 && inFlightNow >= int64(maxConcurrent) {
        slog.Debug("advisory concurrent limit reached, diverting from local",
            "in_flight", inFlightNow, "max_concurrent", maxConcurrent, "model", req.Model)
        if decision := e.tryClusterLocked(cfg, req.Model, snap, reqIsChat(req)); decision != nil {
            return decision
        }
        return &RouteDecision{Backend: CloudBackend, Reason: "concurrent_limit"}
    }

    // P6: Model availability check
    if localModels := snap.localModels(); localModels != nil {
        if !localModels[req.Model] {
            // P6.5: Context window fallback — check if a larger model can serve this
            if fallback, ok := cfg.Config.Routing.Fallback.ContextWindowFallback[req.Model]; ok {
                if localModels[fallback] {
                    slog.Info("context window fallback: using larger model",
                        "original", req.Model,
                        "fallback", fallback,
                    )
                    return &RouteDecision{Backend: LocalBackend, Reason: "context_window_fallback:" + fallback}
                }
            }
            if decision := e.tryClusterLocked(cfg, req.Model, snap, reqIsChat(req)); decision != nil {
                return decision
            }
            // #343: the misroute "model loaded locally but request went to
            // cloud" was silent — name the model and the missing supply key
            // so the operator can either load the model or add a
            // models.supply entry without digging through config.
            slog.Warn("model not in local model set, routing to cloud",
                "model", req.Model,
                "models_supply_entry", "models.supply."+req.Model+" (missing)",
            )
            return &RouteDecision{Backend: CloudBackend, Reason: "model_not_available_locally"}
        }
    }

    // P7: Local priority (default)
    return &RouteDecision{Backend: LocalBackend, Reason: "local_priority"}
}

func (e *Engine) decideEmbeddingLocked(ctx context.Context, cfg *config.ConfigSnapshot, model string, snap routeSnapshot) *RouteDecision {
    // Mode fast-path for embedding
    mode := cfg.Config.Routing.Mode
    switch mode {
    case "local":
        slog.Info("routing mode: local, forcing embedding to local backend")
        return &RouteDecision{Backend: LocalBackend, Reason: "mode_local:embedding"}
    case "cloud":
        if decision := e.tryClusterLocked(cfg, model, snap, false); decision != nil {
            return decision
        }
        slog.Info("routing mode: cloud, forcing embedding to cloud backend")
        return &RouteDecision{Backend: CloudBackend, Reason: "mode_cloud:embedding"}
    case "hybrid":
        // fall through
    }

    // Embedding: local-first if breaker closed + local ready
    if e.breakers["local"].State() == StateOpen || !snap.localReady {
        if decision := e.tryClusterLocked(cfg, model, snap, false); decision != nil {
            return decision
        }
        // #750: no cluster peer and the local plane is down. When no cloud
        // backend serves /v1/embeddings (pool-reported capability), a blind
        // cloud divert may pick an anthropic-protocol adapter that rejects
        // the request — "embeddings not supported" instead of a backoff
        // window (observed 2026-11-29 08:19, BGE-M3 x27). Reject with 429 +
        // Retry-After; the caller retries once local recovers.
        if !e.cloudEmbeddingOK() {
            detail, _ := json.Marshal(map[string]any{
                "type":  "overloaded_error",
                "model": model,
            })
            return &RouteDecision{
                Rejected:         true,
                RejectStatus:     http.StatusTooManyRequests,
                Reason:           "embedding_local_unavailable_no_cloud_fallback",
                RejectDetail:     string(detail),
                RejectRetryAfter: e.breakers["local"].RetryAfterSeconds(),
            }
        }
        return &RouteDecision{Backend: CloudBackend, Reason: "embedding_local_unavailable"}
    }
    return &RouteDecision{Backend: LocalBackend, Reason: "embedding_local_priority"}
}

func (e *Engine) decideRerankLocked(ctx context.Context, cfg *config.ConfigSnapshot, model string, snap routeSnapshot) *RouteDecision {
    // Mode fast-path for rerank
    mode := cfg.Config.Routing.Mode
    switch mode {
    case "local":
        slog.Info("routing mode: local, forcing rerank to local backend")
        return &RouteDecision{Backend: LocalBackend, Reason: "mode_local:rerank"}
    case "cloud":
        if decision := e.tryClusterLocked(cfg, model, snap, false); decision != nil {
            return decision
        }
        slog.Info("routing mode: cloud, forcing rerank to cloud backend")
        return &RouteDecision{Backend: CloudBackend, Reason: "mode_cloud:rerank"}
    case "hybrid":
        // fall through
    }

    // Rerank: typically cloud-only unless the REQUESTED model is locally
    // available. B10 (audit): the inner loop variable shadowed the model
    // param — ANY rerank model in the local set routed local regardless of
    // the requested model (wrong model served), and the breaker check ran
    // per-iteration. Now the requested model must itself be a rerank model,
    // present in the local set, with the local breaker checked once.
    localModels := snap.localModels()
    if snap.localReady && localModels != nil {
        if isRerankModel(model) {
            if _, ok := localModels[model]; ok && e.breakers["local"].State() != StateOpen {
                return &RouteDecision{Backend: LocalBackend, Reason: "rerank_local_available"}
            }
        }
    }

    // Cloud-model allowlist (issue #265): rerank falls through to
    // cluster/cloud below by default — a non-listed model stays local
    // instead of being handed to a cloud rerank endpoint.
    if !modelAllowedByCloudList(model, cfg.Config.Routing.CloudModels) {
        slog.Info("cloud_models allowlist miss, forcing rerank local",
            "model", model,
            "config_version", cfg.Version,
        )
        return &RouteDecision{Backend: LocalBackend, Reason: "cloud_models_allowlist_miss:rerank"}
    }

    if decision := e.tryClusterLocked(cfg, model, snap, false); decision != nil {
        return decision
    }
    return &RouteDecision{Backend: CloudBackend, Reason: "rerank_cloud_default"}
}

func isRerankModel(model string) bool {
    for _, sub := range []string{"rerank", "reranker", "bge-rerank", "cohere-rerank"} {
        if strings.Contains(model, sub) {
            return true
        }
    }
    return false
}

// tryClusterLocked builds a cluster decision. delegateChat (#868) marks the
// chat surface: under cluster master delegation (mode=master,
// ignore_strategy=false) the master owns node selection, so the engine
// returns a node-less cluster decision and the server forwards chat to the
// master's /v1/chat/completions. Pre-selecting a concrete node here would
// double-schedule and could divert to cloud on a stale gateway-side model
// registry even when the master holds a healthy node. Non-chat surfaces
// (embeddings, rerank) and standalone mode keep gateway-owned selection.
func (e *Engine) tryClusterLocked(cfg *config.ConfigSnapshot, model string, snap routeSnapshot, delegateChat bool) *RouteDecision {    if snap.cluster == nil || !cfg.Config.Cluster.Enabled {
        return nil
    }

    if !e.breakers["cluster"].Admit() {
        slog.Debug("cluster breaker open or half-open probe busy, skipping cluster fallback")
        return nil
    }

    if cfg.Config.Cluster.MasterChatDelegation() && delegateChat {
        if snap.cluster.HealthyNodes() == 0 {
            slog.Debug("master delegation: no healthy cluster nodes reported")
            return nil
        }
        slog.Info("routing chat via master delegation (master owns node selection)",
            "model", model)
        return &RouteDecision{Backend: ClusterBackend, Reason: "cluster_master_delegate"}
    }

    if snap.cluster.HealthyNodes() == 0 {
        slog.Debug("no healthy cluster nodes available")
        return nil
    }

    strategy := cfg.Config.Cluster.LoadBalancer
    if strategy == "" {
        strategy = "least-connections"
    }

    nodeID, err := snap.cluster.SelectNodeByModel(strategy, model, cfg.Config.Routing.LocalPriority.MaxConcurrent)
    if err != nil {
        slog.Debug("cluster has no node serving model below slot cap, falling back to cloud",
            "model", model, "strategy", strategy, "error", err)
        return nil
    }

    // RR5: bypass a node whose per-node breaker is open — it tripped itself on
    // repeated failure, so routing to it would just fail again. Fall through to
    // cloud for this request; the node's health-check will reconcile its state.
    // R1: caller (decideLocked) already holds breakerMu.RLock, so use the
    // lock-free variant instead of re-entering the mutex.
    if e.nodeBreakerOpenLocked(nodeID) {
        slog.Info("cluster node breaker open, bypassing to cloud",
            "node_id", nodeID, "model", model)
        return nil
    }

    slog.Info("routing to cluster node",
        "node_id", nodeID, "strategy", strategy, "model", model)
    return &RouteDecision{Backend: ClusterBackend, Reason: "cluster_fallback", NodeID: nodeID}
}

// cloudOrLocalLocked returns the caller-built cloud decision when the cloud breaker
// is closed (cloud reachable); when the cloud breaker is OPEN (cloud known-down) it
// falls back to local instead of returning a cloud decision that would 502 against a
// dead upstream (RC2). No cluster attempt — for request-size rules (P4/P4.5) where a
// cluster node is the same memory class as local and cannot relieve an oversized
// request. reason/CloudTarget from cloudDecision are preserved on the cloud path; the
// local-fallback path appends a _local_fallback suffix for tracing.
// #394: the local fallback is only taken when the local provider can actually
// serve req.Model. A cloud-only model sent local is a guaranteed 404 "Model
// not found" from fusion-mlx — a wasted round trip, a false ERROR log, and a
// cloud-overflow rescue on every occurrence. A cloud-only model keeps the
// cloud decision and fails honestly against cloud instead. An unknown model
// set (nil — refresh worker not warmed yet) keeps the RC2 fallback.
// Called inside decideLocked under breakerMu.RLock — uses the lock-free breaker read.
func (e *Engine) cloudOrLocalLocked(req *RouteRequest, snap routeSnapshot, cloudDecision *RouteDecision) *RouteDecision {
    if e.breakers["cloud"].Admit() {
        return cloudDecision
    }
    // Admit() denies both an OPEN breaker and a busy half-open probe; State()
    // tells them apart for the log (open = cloud known-down, half_open =
    // recovery probe in flight).
    breakerState := e.breakers["cloud"].State().String()
    if localModels := snap.localModels(); !snap.localProviderReady || localModels != nil && !localModels[req.Model] {
        slog.Warn("cloud breaker not admitting but model not servable locally, keeping cloud decision",
            "original_reason", cloudDecision.Reason, "model", req.Model,
            "breaker_state", breakerState)
        return cloudDecision
    }
    slog.Warn("cloud breaker open, falling back to local",
        "original_reason", cloudDecision.Reason, "model", req.Model,
        "breaker_state", breakerState)
    return &RouteDecision{Backend: LocalBackend, Reason: cloudDecision.Reason + "_local_fallback"}
}

// cloudOrFallbackLocked is the cloud-return helper for local-health rules
// (P0.5/P1/P1.5/P2/P2.5/P3): it preserves the existing cluster-first preference
// (another healthy local node beats cloud), then delegates to cloudOrLocalLocked for
// the cloud-vs-local decision. Local-health rules degrade local specifically, so a
// peer cluster node is a valid intermediate escape — unlike request-size rules.
func (e *Engine) cloudOrFallbackLocked(cfg *config.ConfigSnapshot, req *RouteRequest, snap routeSnapshot, cloudDecision *RouteDecision) *RouteDecision {
    if decision := e.tryClusterLocked(cfg, req.Model, snap, reqIsChat(req)); decision != nil {
        return decision
    }
    return e.cloudOrLocalLocked(req, snap, cloudDecision)
}

// tryClusterByPlatformLocked attempts to route to a cluster node on a specific
// platform (D4 dispatch-by-platform, issue #23/#25). Returns nil if cluster is
// disabled, the breaker is open, or no healthy node on that platform — the
// caller then falls back to the rule chain or cloud.
func (e *Engine) tryClusterByPlatformLocked(cfg *config.ConfigSnapshot, platform string, snap routeSnapshot) *RouteDecision {
    if snap.cluster == nil || !cfg.Config.Cluster.Enabled || platform == "" {
        return nil
    }
    if !e.breakers["cluster"].Admit() {
        slog.Debug("cluster breaker open or half-open probe busy, skipping platform cluster dispatch", "platform", platform)
        return nil
    }
    if snap.cluster.HealthyNodesByPlatform(platform) == 0 {
        slog.Debug("no healthy cluster nodes on platform", "platform", platform)
        return nil
    }
    strategy := cfg.Config.Cluster.LoadBalancer
    if strategy == "" {
        strategy = "least-connections"
    }
    nodeID, err := snap.cluster.SelectNodeByPlatform(strategy, platform)
    if err != nil {
        slog.Warn("platform cluster node selection failed", "platform", platform, "error", err)
        return nil
    }
    // RR5: bypass a node whose per-node breaker is open (see tryClusterLocked).
    // R1: caller (decideLocked) already holds breakerMu.RLock — use the
    // lock-free variant instead of re-entering the mutex.
    if e.nodeBreakerOpenLocked(nodeID) {
        slog.Info("cluster node breaker open, bypassing platform dispatch to cloud",
            "node_id", nodeID, "platform", platform)
        return nil
    }
    slog.Info("routing to cluster node by platform", "node_id", nodeID, "platform", platform, "strategy", strategy)
    return &RouteDecision{Backend: ClusterBackend, Reason: "cluster_platform:" + platform, NodeID: nodeID}
}

// classifyIntentUnlocked runs the heuristic and (if enabled) the LLM intent
// classifier LOCK-FREE. B1: the LLM classifier is a blocking HTTP call (2s
// timeout); doing it under e.mu.RLock starved every engine writer (breaker
// transitions, config updates) for the duration of one slow classification.
// The caller snapshots e.classifier / e.heuristicClassifier under RLock and
// passes the pointer values here, so a concurrent SetIntentClassifier cannot
// race the read (the classifier it points at remains valid — implementations
// are safe for concurrent use per the interface doc). Returns the IntentResult
// the dispatch side should act on, or nil to defer to the rule chain. No
// shared engine state is read here; the adapter lookup is consulted under lock
// in decideIntentLocked.
func (e *Engine) classifyIntentUnlocked(ctx context.Context, cfg *config.ConfigSnapshot, req *RouteRequest, llmClassifier, heuristicClassifier IntentClassifier) *IntentResult {
    // Heuristic-first: the in-process sub-ms classifier runs before the LLM
    // classifier on every request (latency lever for <20ms gateway overhead).
    // When it returns IntentCode with sufficient confidence, it short-circuits
    // the sync LLM classifier entirely (the dominant latency killer on the
    // code path). The result is tagged so the dispatch side logs the heuristic
    // source label rather than the LLM one.
    hc := cfg.Config.Routing.HeuristicClassifier
    if hc.Enabled && heuristicClassifier != nil {
        hRes := classifyAndLog(ctx, heuristicClassifier, req)
        if hRes.Intent == IntentCode && hRes.Confidence >= hc.MinConfidence {
            if hRes.Params == nil {
                hRes.Params = map[string]string{}
            }
            hRes.Params["_source"] = "heuristic"
            return hRes
        }
        if hRes.Intent != IntentUnknown {
            slog.Debug("heuristic classified non-code intent, falling through to LLM classifier/rule chain",
                "intent", hRes.Intent, "confidence", hRes.Confidence, "model", req.Model)
        }
    }

    ic := cfg.Config.Routing.IntentClassifier
    if !ic.Enabled {
        return nil
    }
    classifier := llmClassifier
    if classifier == nil {
        classifier = NoopClassifier{}
    }
    res := classifyAndLog(ctx, classifier, req)
    if res.Intent == IntentUnknown {
        return nil
    }
    // #20 E2E fix: preserve guard-blocked intent even when router confidence
    // is below threshold. Jailbreak/PII prompts confuse the router's domain
    // classifier (low confidence), but the guard preset independently detects
    // the threat. Without this early return, the confidence check below
    // discards the IntentResult (returns nil), and decideLocked never sees
    // _guard_blocked → the 403 chain breaks. The guard must win over router
    // confidence — a blocked request must never reach any backend.
    if res.Params != nil {
        if blocked, ok := res.Params["_guard_blocked"]; ok && blocked == "true" {
            return res
        }
    }
    if res.Confidence < ic.MinConfidence {
        slog.Info("intent confidence below threshold, deferring to rule chain",
            "intent", res.Intent, "confidence", res.Confidence, "min", ic.MinConfidence)
        return nil
    }
    if res.Params == nil {
        res.Params = map[string]string{}
    }
    // AC8: preserve the classifier-set _source label. LayaClassifier tags
    // "laya" / "laya_fallback" / "laya_trivial"; RouterLightClassifier leaves
    // it unset. Only default to "llm" when the classifier did not tag itself,
    // so downstream dispatch + decision logs can distinguish laya vs
    // router_light.
    if _, set := res.Params["_source"]; !set {
        res.Params["_source"] = "llm"
    }
    return res
}

// decideIntentLocked is the D4 semantic intent layer (issue #22/#23/#25).
// It runs before the P0-P7 rule chain. Returns nil to defer to the rule chain
// (intent unknown, low confidence, disabled, or no target platform available).
// B1: the intent classification (heuristic + LLM HTTP) now runs lock-free in
// classifyIntentUnlocked before Decide takes any lock; this method only does
// dispatch (adapter lookup + tryCluster*Locked) from the precomputed result.
// E8: called under breakerMu.RLock — breaker reads from e.breakers, wiring
// (adapterLookup, cluster) from the pre-captured snap. No e.mu.
func (e *Engine) decideIntentLocked(ctx context.Context, cfg *config.ConfigSnapshot, req *RouteRequest, res *IntentResult, snap routeSnapshot) *RouteDecision {
    if res == nil {
        return nil
    }

    // Issue #195: laya-guard 403 short-circuit. If the classifier flagged the
    // request as guard-blocked (is_sensitive ≥ threshold → preset=guard → a
    // dimension exceeded), return a Rejected decision BEFORE any dispatch.
    // The server layer translates this to HTTP 403 so the request never
    // reaches fusion-mlx (VRAM never consumed for blocked requests). Fail-open
    // when the guard endpoint was unavailable — LayaClassifier leaves
    // _guard_blocked unset in that case (issue #195 §4).
    if res.Params != nil {
        if blocked, ok := res.Params["_guard_blocked"]; ok && blocked == "true" {
            detail := res.Params["_guard_detail"]
            return &RouteDecision{
                Backend:      LocalBackend,
                Reason:       "laya_guard_blocked",
                Rejected:     true,
                RejectDetail: detail,
            }
        }
    }

    // IntentLightweight: prefer Mac local. Don't force — let the rule chain
    // apply hardware/circuit-breaker protections; it already routes to local
    // when healthy. So defer (return nil) for lightweight.
    if res.Intent == IntentLightweight {
        return nil
    }

    source := res.Params["_source"]

    // IntentCode (heuristic or LLM path): dispatch to LocalBackend + LoRA
    // hot-swap using the configured code_adapter. The adapter comes from the
    // classifier Params (if it set one) or the heuristic config fallback. With
    // no adapter configured, defer to the rule chain (bare base).
    if res.Intent == IntentCode {
        adapter := res.Params["code_adapter"]
        if adapter == "" {
            adapter = cfg.Config.Routing.HeuristicClassifier.CodeAdapter
        }
        if adapter == "" {
            slog.Info(source+": code intent but no code_adapter configured, deferring to rule chain",
                "confidence", res.Confidence, "model", req.Model)
            return nil
        }
        // Best-effort adapter validation (heuristic path only — the LLM path
        // preserved the original behavior of no pre-dispatch index check): if
        // an adapter index is wired and does not list this adapter, log a
        // warning but still dispatch — the index may be stale or not yet
        // refreshed, and suppressing a valid code intent is worse than a
        // possibly-missing adapter (fusion-mlx will error on hot-swap if truly
        // absent).
        if source == "heuristic" && snap.adapterLookup != nil && !snap.adapterLookup.Has(adapter) {
            slog.Warn("heuristic: code_adapter not found in adapter index, dispatching anyway (index may be stale)",
                "adapter", adapter, "model", req.Model)
        }
        // Resolve the bare adapter name to the absolute adapter directory path
        // that fusion-mlx's per-request "adapters" field requires (a bare name
        // is rejected with AdapterPathError). When the index has no path (nil
        // lookup or stale entry), fall back to the bare name so dispatch still
        // proceeds (best-effort); fusion-mlx surfaces the error if the adapter
        // is truly unresolvable.
        adapterPath := resolveAdapterPath(snap.adapterLookup, adapter)
        slog.Info(source+": code intent routed to local + lora hot-swap",
            "adapter", adapter, "adapter_path", adapterPath,
            "confidence", res.Confidence, "model", req.Model)
        return &RouteDecision{
            Backend: LocalBackend,
            Reason:  "intent:code:lora:" + adapter,
            Adapter: adapterPath,
        }
    }

    // Heavy model / diffusion: dispatch to the target platform's cluster node
    // (Windows CUDA by default). Fall back to cloud if no platform node.
    pr := cfg.Config.Cluster.PlatformRouting
    platform := PlatformForIntent(res.Intent, pr.HeavyModelPlatform, pr.DiffusionPlatform)
    if platform == "" {
        return nil
    }
    if decision := e.tryClusterByPlatformLocked(cfg, platform, snap); decision != nil {
        decision.Reason = "intent:" + string(res.Intent) + ":" + decision.Reason
        return decision
    }
    // No healthy node on target platform — fall back to cloud, with a reason
    // that records the original intent for observability.
    slog.Info("no cluster node on target platform, falling back to cloud",
        "intent", res.Intent, "platform", platform)
    return &RouteDecision{Backend: CloudBackend, Reason: "intent:" + string(res.Intent) + ":no_platform_node"}
}

// resolveAdapterPath maps a bare LoRA adapter name (the configured
// code_adapter, e.g. "lora-code") to the absolute adapter directory path that
// fusion-mlx's per-request "adapters" field requires. fusion-mlx rejects a
// bare name with AdapterPathError; the full path (sourced from the adapter
// index's adapter_path field, populated by fusion-mlx's
// GET /admin/api/fine-tune/adapters) is what hot-swap consumes.
//
// Best-effort: a nil lookup (no index wired) or an absent/stale entry returns
// the bare name unchanged. Dispatch still proceeds so a stale index never
// suppresses a valid code intent; fusion-mlx surfaces the hot-swap error if
// the adapter is truly unresolvable, and the index refreshes on its schedule.
func resolveAdapterPath(lookup AdapterLookup, name string) string {
    if lookup == nil || name == "" {
        return name
    }
    if path, ok := lookup.Path(name); ok {
        return path
    }
    slog.Warn("adapter path not resolved from index, dispatching bare name",
        "adapter", name)
    return name
}

func resolveCloudByTier(budget tokenizer.TokenBudget, tier config.TokenTierConfig) string {
    var tokenValue int
    switch tier.Metric {
    case "input":
        tokenValue = budget.InputTokens
    case "output":
        tokenValue = budget.PredictOutputTokens
    default:
        tokenValue = budget.TotalBudget
    }

    slog.Debug("resolving cloud by token tier",
        "metric", tier.Metric,
        "token_value", tokenValue,
        "rules_count", len(tier.Rules),
    )

    for _, rule := range tier.Rules {
        if rule.MaxTokens == 0 || tokenValue <= rule.MaxTokens {
            slog.Debug("token tier rule matched",
                "max_tokens", rule.MaxTokens,
                "backend", rule.Backend,
                "token_value", tokenValue,
            )
            return rule.Backend
        }
    }

    slog.Debug("no token tier rule matched", "token_value", tokenValue)
    return ""
}

func resolveCloudByRatio(ratio float64, rt config.RatioTierConfig) string {
    slog.Debug("resolving cloud by ratio tier",
        "ratio", ratio,
        "rules_count", len(rt.Rules),
    )

    for _, rule := range rt.Rules {
        if ratio <= rule.MaxRatio {
            slog.Debug("ratio tier rule matched",
                "max_ratio", rule.MaxRatio,
                "backend", rule.Backend,
                "ratio", ratio,
            )
            return rule.Backend
        }
    }

    slog.Debug("no ratio tier rule matched, ratio exceeds all tiers", "ratio", ratio)
    return ""
}