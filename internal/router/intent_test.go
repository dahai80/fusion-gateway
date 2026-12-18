package router

import (
    "context"
    "sync"
    "testing"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/hardware"
    "github.com/fusion-gateway/fusion-gateway/internal/observability"
    "github.com/fusion-gateway/fusion-gateway/internal/tokenizer"
)

// stubClassifier returns a fixed IntentResult for testing the P-1 semantic
// layer without the real fusion-router-light model (upstream: fusion-trainer
// issue-tr-3, not yet trained).
type stubClassifier struct {
    result *IntentResult
    err    error
}

func (s stubClassifier) Classify(_ context.Context, _ *RouteRequest) (*IntentResult, error) {
    if s.err != nil {
        return nil, s.err
    }
    if s.result == nil {
        return &IntentResult{Intent: IntentUnknown, Confidence: 0}, nil
    }
    return s.result, nil
}

// slowClassifier sleeps for a configurable duration before returning, used to
// test the #204 SLO breach metric in classifyAndLog.
type slowClassifier struct {
    delay time.Duration
}

func (s slowClassifier) Classify(_ context.Context, _ *RouteRequest) (*IntentResult, error) {
    time.Sleep(s.delay)
    return &IntentResult{
        Intent:     IntentLightweight,
        Confidence: 0.9,
        Params:     map[string]string{"_source": "laya"},
    }, nil
}

// TestClassifyAndLog_SLOBreachMetric verifies that classifyAndLog records a
// SLO breach (latency > 15ms) to the Prometheus counter. A slow classifier
// (20ms) must increment fusion_gateway_classifier_slo_breach_total{source=laya}.
func TestClassifyAndLog_SLOBreachMetric(t *testing.T) {
    ctx := context.Background()
    req := &RouteRequest{Model: "test-model", Text: "hello world"}

    before := observability.ClassifierSLOBreachValue("laya")
    res := classifyAndLog(ctx, slowClassifier{delay: 20 * time.Millisecond}, req)
    after := observability.ClassifierSLOBreachValue("laya")

    if res == nil || res.Intent != IntentLightweight {
        t.Fatalf("expected IntentLightweight result, got %v", res)
    }
    if after != before+1 {
        t.Fatalf("expected SLO breach count %v, got %v (before=%v)",
            before+1, after, before)
    }
}

// TestClassifyAndLog_NoSLOBreachWhenFast verifies no breach is recorded when
// the classifier is well under the 15ms threshold.
func TestClassifyAndLog_NoSLOBreachWhenFast(t *testing.T) {
    ctx := context.Background()
    req := &RouteRequest{Model: "test-model", Text: "hi"}

    before := observability.ClassifierSLOBreachValue("llm")
    classifyAndLog(ctx, stubClassifier{
        result: &IntentResult{Intent: IntentLightweight, Confidence: 0.9},
    }, req)
    after := observability.ClassifierSLOBreachValue("llm")

    if after != before {
        t.Fatalf("expected no SLO breach for fast classifier, got %v (before=%v)",
            after, before)
    }
}

func newIntentEngine(t *testing.T, cfg *config.ConfigSnapshot, classifier IntentClassifier) *Engine {
    t.Helper()
    hw := hardware.NewCollector(&cfg.Config.Hardware)
    e := NewEngine(cfg, hw)
    e.SetLocalReady(true)
    if classifier != nil {
        e.SetIntentClassifier(classifier)
    }
    return e
}

func intentCtx(cfg *config.ConfigSnapshot) context.Context {
    budget := tokenizer.TokenBudget{InputTokens: 10, TotalBudget: 20}
    ctx := tokenizer.WithTokenBudget(context.Background(), budget)
    return config.WithSnapshot(ctx, cfg)
}

// NoopClassifier always returns unknown, so the semantic layer is a no-op and
// existing P0-P7 behavior must be preserved (defers to the rule chain).
func TestNoopClassifier_ReturnsUnknown(t *testing.T) {
    res, err := NoopClassifier{}.Classify(context.Background(), &RouteRequest{Model: "m"})
    if err != nil {
        t.Fatalf("noop classifier errored: %v", err)
    }
    if res.Intent != IntentUnknown {
        t.Fatalf("expected unknown intent, got %s", res.Intent)
    }
}

func TestDecideIntent_DisabledDefersToRuleChain(t *testing.T) {
    cfg := defaultTestSnapshot()
    e := newIntentEngine(t, cfg, stubClassifier{result: &IntentResult{Intent: IntentHeavyModel, Confidence: 0.99}})
    req := &RouteRequest{Model: "test-model", Stream: false}
    dec := e.Decide(intentCtx(cfg), req)
    if dec.Backend != LocalBackend {
        t.Fatalf("expected rule-chain local when intent disabled, got %s: %s", dec.Backend, dec.Reason)
    }
    if dec.Reason == "intent:heavy_model:cluster_platform:windows-cuda" {
        t.Fatalf("intent layer fired despite being disabled")
    }
}

func TestDecideIntent_UnknownDefersToRuleChain(t *testing.T) {
    cfg := defaultTestSnapshot()
    cfg.Config.Routing.IntentClassifier.Enabled = true
    e := newIntentEngine(t, cfg, stubClassifier{result: &IntentResult{Intent: IntentUnknown, Confidence: 0.9}})
    req := &RouteRequest{Model: "test-model", Stream: false}
    dec := e.Decide(intentCtx(cfg), req)
    if dec.Backend != LocalBackend {
        t.Fatalf("expected rule-chain local for unknown intent, got %s: %s", dec.Backend, dec.Reason)
    }
}

func TestDecideIntent_LowConfidenceDefersToRuleChain(t *testing.T) {
    cfg := defaultTestSnapshot()
    cfg.Config.Routing.IntentClassifier.Enabled = true
    cfg.Config.Routing.IntentClassifier.MinConfidence = 0.8
    e := newIntentEngine(t, cfg, stubClassifier{result: &IntentResult{Intent: IntentHeavyModel, Confidence: 0.5}})
    req := &RouteRequest{Model: "test-model", Stream: false}
    dec := e.Decide(intentCtx(cfg), req)
    if dec.Backend != LocalBackend {
        t.Fatalf("expected rule-chain local for low-confidence intent, got %s: %s", dec.Backend, dec.Reason)
    }
}

func TestDecideIntent_LightweightDefersToRuleChain(t *testing.T) {
    cfg := defaultTestSnapshot()
    cfg.Config.Routing.IntentClassifier.Enabled = true
    e := newIntentEngine(t, cfg, stubClassifier{result: &IntentResult{Intent: IntentLightweight, Confidence: 0.99}})
    req := &RouteRequest{Model: "test-model", Stream: false}
    dec := e.Decide(intentCtx(cfg), req)
    if dec.Backend != LocalBackend {
        t.Fatalf("expected rule-chain local for lightweight intent, got %s: %s", dec.Backend, dec.Reason)
    }
}

// Heavy-model intent with a healthy Windows-CUDA cluster node must dispatch to
// that node by platform (issue #23/#25 scaffolding).
func TestDecideIntent_HeavyModelDispatchesToPlatformCluster(t *testing.T) {
    cfg := defaultTestSnapshot()
    cfg.Config.Routing.IntentClassifier.Enabled = true
    cfg.Config.Routing.IntentClassifier.MinConfidence = 0.5
    cfg.Config.Cluster.Enabled = true
    cfg.Config.Cluster.PlatformRouting.Enabled = true
    cfg.Config.Cluster.PlatformRouting.HeavyModelPlatform = "windows-cuda"

    e := newIntentEngine(t, cfg, stubClassifier{result: &IntentResult{Intent: IntentHeavyModel, Confidence: 0.9}})
    e.SetClusterSelector(&mockClusterSelector{
        healthy:       1,
        nodeID:        "win-node-1",
        platformNodes: map[string]int{"windows-cuda": 1},
        platformNode:  map[string]string{"windows-cuda": "win-node-1"},
    })

    req := &RouteRequest{Model: "big-llm", Stream: false}
    dec := e.Decide(intentCtx(cfg), req)
    if dec.Backend != ClusterBackend {
        t.Fatalf("expected cluster dispatch for heavy intent, got %s: %s", dec.Backend, dec.Reason)
    }
    if dec.NodeID != "win-node-1" {
        t.Fatalf("expected win-node-1, got %s", dec.NodeID)
    }
    if dec.Reason != "intent:heavy_model:cluster_platform:windows-cuda" {
        t.Fatalf("unexpected reason: %s", dec.Reason)
    }
}

func TestDecideIntent_MasterDelegationPreservesPlatformChat(t *testing.T) {
    cfg := defaultTestSnapshot()
    cfg.Config.Routing.IntentClassifier.Enabled = true
    cfg.Config.Routing.IntentClassifier.MinConfidence = 0.5
    cfg.Config.Cluster.Enabled = true
    cfg.Config.Cluster.PlatformRouting.Enabled = true
    cfg.Config.Cluster.PlatformRouting.HeavyModelPlatform = "windows-cuda"

    e := newIntentEngine(t, cfg, stubClassifier{result: &IntentResult{Intent: IntentHeavyModel, Confidence: 0.9}})
    e.SetClusterSelector(&delegatingMockClusterSelector{mockClusterSelector{
        healthy:       1,
        platformNodes: map[string]int{"windows-cuda": 1},
        platformNode:  map[string]string{"windows-cuda": "win-node-1"},
    }})

    dec := e.Decide(intentCtx(cfg), &RouteRequest{Model: "big-llm", Stream: false})
    if dec.Backend != ClusterBackend || dec.NodeID != "win-node-1" || dec.Reason != "intent:heavy_model:cluster_platform:windows-cuda" {
        t.Fatalf("explicit platform chat must keep concrete node, got backend=%s node=%q reason=%q", dec.Backend, dec.NodeID, dec.Reason)
    }
}

// Diffusion intent dispatches to its configured platform node.
func TestDecideIntent_DiffusionDispatchesToPlatformCluster(t *testing.T) {
    cfg := defaultTestSnapshot()
    cfg.Config.Routing.IntentClassifier.Enabled = true
    cfg.Config.Routing.IntentClassifier.MinConfidence = 0.5
    cfg.Config.Cluster.Enabled = true
    cfg.Config.Cluster.PlatformRouting.Enabled = true
    cfg.Config.Cluster.PlatformRouting.DiffusionPlatform = "windows-cuda"

    e := newIntentEngine(t, cfg, stubClassifier{result: &IntentResult{Intent: IntentDiffusion, Confidence: 0.9}})
    e.SetClusterSelector(&mockClusterSelector{
        healthy:       1,
        nodeID:        "win-diff-1",
        platformNodes: map[string]int{"windows-cuda": 1},
        platformNode:  map[string]string{"windows-cuda": "win-diff-1"},
    })

    req := &RouteRequest{Model: "sdxl", Stream: false}
    dec := e.Decide(intentCtx(cfg), req)
    if dec.Backend != ClusterBackend {
        t.Fatalf("expected cluster dispatch for diffusion intent, got %s: %s", dec.Backend, dec.Reason)
    }
    if dec.NodeID != "win-diff-1" {
        t.Fatalf("expected win-diff-1, got %s", dec.NodeID)
    }
    if dec.Reason != "intent:diffusion:cluster_platform:windows-cuda" {
        t.Fatalf("unexpected reason: %s", dec.Reason)
    }
}

// When the target platform has no healthy node, the semantic layer falls back
// to cloud (not the rule chain) so the intent is still honored observably.
func TestDecideIntent_NoPlatformNodeFallsBackToCloud(t *testing.T) {
    cfg := defaultTestSnapshot()
    cfg.Config.Routing.IntentClassifier.Enabled = true
    cfg.Config.Routing.IntentClassifier.MinConfidence = 0.5
    cfg.Config.Cluster.Enabled = true
    cfg.Config.Cluster.PlatformRouting.Enabled = true
    cfg.Config.Cluster.PlatformRouting.HeavyModelPlatform = "windows-cuda"

    e := newIntentEngine(t, cfg, stubClassifier{result: &IntentResult{Intent: IntentHeavyModel, Confidence: 0.9}})
    e.SetClusterSelector(&mockClusterSelector{
        healthy:       0,
        platformNodes: map[string]int{"windows-cuda": 0},
        platformNode:  map[string]string{},
    })

    req := &RouteRequest{Model: "big-llm", Stream: false}
    dec := e.Decide(intentCtx(cfg), req)
    if dec.Backend != CloudBackend {
        t.Fatalf("expected cloud fallback when no platform node, got %s: %s", dec.Backend, dec.Reason)
    }
    if dec.Reason != "intent:heavy_model:no_platform_node" {
        t.Fatalf("unexpected reason: %s", dec.Reason)
    }
}

// Cluster disabled -> no platform dispatch possible -> cloud fallback.
func TestDecideIntent_ClusterDisabledFallsBackToCloud(t *testing.T) {
    cfg := defaultTestSnapshot()
    cfg.Config.Routing.IntentClassifier.Enabled = true
    cfg.Config.Routing.IntentClassifier.MinConfidence = 0.5
    cfg.Config.Cluster.Enabled = false
    cfg.Config.Cluster.PlatformRouting.Enabled = true
    cfg.Config.Cluster.PlatformRouting.HeavyModelPlatform = "windows-cuda"

    e := newIntentEngine(t, cfg, stubClassifier{result: &IntentResult{Intent: IntentHeavyModel, Confidence: 0.9}})

    req := &RouteRequest{Model: "big-llm", Stream: false}
    dec := e.Decide(intentCtx(cfg), req)
    if dec.Backend != CloudBackend {
        t.Fatalf("expected cloud fallback when cluster disabled, got %s: %s", dec.Backend, dec.Reason)
    }
}

// Classifier error must not break routing — fall back to the rule chain.
func TestDecideIntent_ClassifierErrorDefersToRuleChain(t *testing.T) {
    cfg := defaultTestSnapshot()
    cfg.Config.Routing.IntentClassifier.Enabled = true
    e := newIntentEngine(t, cfg, stubClassifier{err: context.DeadlineExceeded})
    req := &RouteRequest{Model: "test-model", Stream: false}
    dec := e.Decide(intentCtx(cfg), req)
    if dec.Backend != LocalBackend {
        t.Fatalf("expected rule-chain local when classifier errors, got %s: %s", dec.Backend, dec.Reason)
    }
}

func TestPlatformForIntent(t *testing.T) {
    if got := PlatformForIntent(IntentHeavyModel, "", ""); got != "windows-cuda" {
        t.Fatalf("heavy default platform = %q, want windows-cuda", got)
    }
    if got := PlatformForIntent(IntentDiffusion, "", ""); got != "windows-cuda" {
        t.Fatalf("diffusion default platform = %q, want windows-cuda", got)
    }
    if got := PlatformForIntent(IntentHeavyModel, "rocm", ""); got != "rocm" {
        t.Fatalf("heavy override platform = %q, want rocm", got)
    }
    if got := PlatformForIntent(IntentLightweight, "windows-cuda", "windows-cuda"); got != "" {
        t.Fatalf("lightweight platform = %q, want empty", got)
    }
    if got := PlatformForIntent(IntentUnknown, "x", "y"); got != "" {
        t.Fatalf("unknown platform = %q, want empty", got)
    }
}

// blockingClassifier sleeps inside Classify to simulate the LLM classifier's
// blocking HTTP call. Used by TestDecideIntent_ClassifierRunsOutsideLock (B1)
// to assert the engine does not hold e.mu while classifying: a writer
// (SetLocalReady) must be able to complete DURING the classification.
type blockingClassifier struct {
    inClassify  *sync.WaitGroup // signal: Classify has started
    releaseClassify chan struct{} // blocked until released by the test
    writerDone  *sync.WaitGroup // signal: the writer finished
    engine      *Engine
}

func (b *blockingClassifier) Classify(_ context.Context, _ *RouteRequest) (*IntentResult, error) {
    b.inClassify.Done()
    // While blocked here, the test launches SetLocalReady. If Decide still
    // held e.mu.RLock across Classify, the writer's e.mu.Lock() would stall
    // until releaseClassify closed — writerDone would not fire before the
    // outer timeout, failing the test.
    <-b.releaseClassify
    return &IntentResult{Intent: IntentUnknown, Confidence: 0}, nil
}

// TestDecideIntent_ClassifierRunsOutsideLock (B1) guards the RLock-across-I/O
// regression: the LLM classifier is a blocking HTTP call (2s timeout). If it
// runs under e.mu.RLock, every writer (SetLocalReady/UpdateConfig/Trip/...) is
// starved for the duration. We assert a writer completes concurrently with the
// in-flight classification, which is only possible if the lock was released
// before Classify is invoked.
func TestDecideIntent_ClassifierRunsOutsideLock(t *testing.T) {
    cfg := defaultTestSnapshot()
    cfg.Config.Routing.IntentClassifier.Enabled = true
    e := newIntentEngine(t, cfg, nil) // classifier wired below

    inClassify := &sync.WaitGroup{}
    inClassify.Add(1)
    releaseClassify := make(chan struct{})
    writerDone := &sync.WaitGroup{}
    writerDone.Add(1)
    bc := &blockingClassifier{
        inClassify:     inClassify,
        releaseClassify: releaseClassify,
        writerDone:     writerDone,
        engine:         e,
    }
    e.SetIntentClassifier(bc)

    // Run Decide on a goroutine — it will block inside Classify until released.
    decDone := make(chan *RouteDecision, 1)
    go func() {
        req := &RouteRequest{Model: "test-model", Text: "any", Stream: false}
        decDone <- e.Decide(intentCtx(cfg), req)
    }()

    // Wait until Classify is actually executing, then fire a writer. The writer
    // must NOT be blocked behind the (released) RLock.
    inClassify.Wait()
    go func() {
        e.SetLocalReady(false)
        writerDone.Done()
    }()

    writerFinished := make(chan struct{})
    go func() {
        writerDone.Wait()
        close(writerFinished)
    }()
    select {
    case <-writerFinished:
        // pass — writer completed while Classify was still blocked => lock free
    case <-time.After(2 * time.Second):
        t.Fatalf("B1 regression: SetLocalReady blocked for >2s during intent classification — classifier still holds e.mu.RLock")
    }

    // Unblock Classify so Decide can finish and the test goroutine exits.
    close(releaseClassify)
    select {
    case dec := <-decDone:
        if dec == nil {
            t.Fatalf("expected a route decision, got nil")
        }
    case <-time.After(2 * time.Second):
        t.Fatalf("Decide did not return after Classify released")
    }
}
