package router

import (
    "context"
    "encoding/json"
    "math"
    "os"
    "path/filepath"
    "strings"
    "testing"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/hardware"
    "github.com/fusion-gateway/fusion-gateway/internal/tokenizer"
)

func canary843Controller(t *testing.T, dataDir string) (*CanaryRollbackController, *time.Time) {
    t.Helper()
    cfg := config.CanaryRollbackConfig{
        Enabled: true,
        DryRun: false,
        ErrorRateThreshold: 0.10,
        TimeoutRateThreshold: 0.05,
        WindowSeconds: 60,
        CooldownSeconds: 300,
        WarmupSeconds: 30,
        MinimumSamples: 2,
        StableMinimumSamples: 2,
        Roles: []string{"coder", "reviewer"},
    }
    now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
    controller := NewCanaryRollbackController(cfg, dataDir)
    controller.nowFn = func() time.Time { return now }
    t.Cleanup(func() { controller.nowFn = time.Now })
    return controller, &now
}

func canary843Evidence(outcome CanaryOutcome) CanaryOutcome {
    if outcome.Model == "" {
        outcome.Model = "qwen"
    }
    if outcome.Adapter == "" {
        outcome.Adapter = "lora-nightly"
    }
    if outcome.Role == "" {
        outcome.Role = "coder"
    }
    if outcome.Timestamp.IsZero() {
        outcome.Timestamp = time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
    }
    outcome.EvidenceComplete = true
    return outcome
}

func canary843SeedStable(t *testing.T, controller *CanaryRollbackController, role string) {
    t.Helper()
    for i := 0; i < 2; i++ {
        controller.Record(canary843Evidence(CanaryOutcome{Role: role, Group: "stable"}))
    }
}

func Test843_FirstRealOutcomeIsNotOlderThanRoleWindow(t *testing.T) {
    controller, now := canary843Controller(t, "")
    controller.cfg.WarmupSeconds = -1
    controller.Record(CanaryOutcome{
        Model: "qwen", Role: "coder", Adapter: "lora-nightly", Group: "canary",
        Timestamp: *now, EvidenceComplete: true,
    })
    status := controller.Status()
    if len(status) != 1 || status[0].Canary.Samples != 1 {
        t.Fatalf("first completed request was excluded from its own window: %+v", status)
    }
}

func Test843_RollbackRequiresErrorAndTimeoutThresholds(t *testing.T) {
    tests := []struct {
        name string
        canary CanaryOutcome
    }{
        {name: "error", canary: CanaryOutcome{Error: true}},
        {name: "timeout", canary: CanaryOutcome{Timeout: true}},
    }
    for _, tc := range tests {
        t.Run(tc.name, func(t *testing.T) {
            controller, now := canary843Controller(t, "")
            outcome := tc.canary
            outcome.Group = "canary"
            controller.Record(canary843Evidence(outcome))
            if got := controller.Apply("qwen", "coder", "space-threshold").Group; got != "canary" {
                t.Fatalf("one below-minimum sample rolled back: %q", got)
            }
            canary843SeedStable(t, controller, "coder")
            outcome.Timestamp = now.Add(31 * time.Second)
            *now = outcome.Timestamp
            controller.Record(canary843Evidence(outcome))
            outcome.Timestamp = now.Add(time.Second)
            *now = outcome.Timestamp
            controller.Record(canary843Evidence(outcome))
            if got := controller.Apply("qwen", "coder", "space-threshold").Group; got != "stable" {
                t.Fatalf("decisive breach did not roll back: %q", got)
            }
            status := controller.Status()
            if len(status) != 1 || status[0].State != CanaryRolledBack || status[0].Reason == "" {
                t.Fatalf("rollback status missing: %+v", status)
            }
        })
    }
}

func Test843_WarmupMinimumSamplesAndStableBaselineGateDecisions(t *testing.T) {
    controller, now := canary843Controller(t, "")
    failed := canary843Evidence(CanaryOutcome{Group: "canary", Error: true})
    controller.Record(failed)
    controller.Record(failed)
    if got := controller.Status()[0].State; got != CanaryWarmup {
        t.Fatalf("warmup samples made a decision: %q", got)
    }
    *now = now.Add(31 * time.Second)
    failed.Timestamp = *now
    controller.Record(failed)
    controller.Record(failed)
    if got := controller.Status()[0].State; got != CanaryHold {
        t.Fatalf("rollback happened without stable baseline: %q", got)
    }
    canary843SeedStable(t, controller, "coder")
    if got := controller.Status()[0].State; got != CanaryRolledBack {
        t.Fatalf("settled samples and stable baseline did not decide: %q", got)
    }
}

func Test843_EmptyInvalidAndIncompleteEvidenceHolds(t *testing.T) {
    controller, now := canary843Controller(t, "")
    canary843SeedStable(t, controller, "coder")
    controller.Record(canary843Evidence(CanaryOutcome{Group: "canary"}))
    if got := controller.Status()[0].State; got != CanaryWarmup {
        t.Fatalf("warmup evidence skipped: %q", got)
    }
    *now = now.Add(31 * time.Second)
    controller.Record(canary843Evidence(CanaryOutcome{Group: "canary", Timestamp: *now}))
    *now = now.Add(time.Second)
    controller.Record(canary843Evidence(CanaryOutcome{Group: "canary", Timestamp: *now}))
    if got := controller.Status()[0].State; got != CanaryObserve {
        t.Fatalf("healthy baseline did not observe: %q", got)
    }
    controller.Record(CanaryOutcome{Model: "qwen", Role: "coder", Adapter: "lora-nightly", Group: "canary", Error: true})
    controller.Record(canary843Evidence(CanaryOutcome{Group: "canary", Error: true, Timestamp: now.Add(-2 * time.Minute)}))
    controller.Record(canary843Evidence(CanaryOutcome{Group: "canary", Error: true, ErrorRate: math.NaN()}))
    controller.Record(canary843Evidence(CanaryOutcome{Group: "canary", Error: true, TimeoutRate: math.Inf(1)}))
    if got := controller.Status()[0].State; got != CanaryHold {
        t.Fatalf("invalid or incomplete evidence promoted/rolled back: %q", got)
    }
    empty, _ := canary843Controller(t, "")
    if got := empty.Evaluate("qwen", "coder", "lora-nightly").State; got != CanaryHold {
        t.Fatalf("empty evidence state = %q, want HOLD", got)
    }
}

func Test843_DryRunRecordsWouldRollbackWithoutChangingRouting(t *testing.T) {
    controller, now := canary843Controller(t, "")
    controller.cfg.DryRun = true
    canary843SeedStable(t, controller, "coder")
    for i := 0; i < 2; i++ {
        controller.Record(canary843Evidence(CanaryOutcome{Group: "canary", Error: true}))
    }
    *now = now.Add(31 * time.Second)
    for i := 0; i < 2; i++ {
        controller.Record(canary843Evidence(CanaryOutcome{Group: "canary", Error: true, Timestamp: *now}))
    }
    if got := controller.Apply("qwen", "coder", "space-dry").Adapter; got != "lora-nightly" {
        t.Fatalf("dry-run changed routing: %q", got)
    }
    history := controller.History()
    if len(history) != 1 || history[0].Action != "would_rollback" || history[0].Applied {
        t.Fatalf("dry-run history mismatch: %+v", history)
    }
    *now = now.Add(time.Hour)
    if got := controller.Apply("qwen", "coder", "space-dry").Adapter; got != "lora-nightly" {
        t.Fatalf("dry-run cooldown leaked into routing: %q", got)
    }
}

func Test843_RollbackCooldownRoleIsolationAndStableSticky(t *testing.T) {
    controller, now := canary843Controller(t, "")
    canary843SeedStable(t, controller, "coder")
    for i := 0; i < 2; i++ {
        controller.Record(canary843Evidence(CanaryOutcome{Group: "canary", Error: true}))
    }
    *now = now.Add(31 * time.Second)
    for i := 0; i < 2; i++ {
        controller.Record(canary843Evidence(CanaryOutcome{Group: "canary", Error: true, Timestamp: *now}))
    }
    for _, space := range []string{"space-a", "space-b", "space-a"} {
        got := controller.Apply("qwen", "coder", space)
        if got.Adapter != "" || got.Group != "stable" {
            t.Fatalf("stable sticky mismatch for %q: %+v", space, got)
        }
    }
    if got := controller.Apply("qwen", "reviewer", "space-other").Adapter; got != "" {
        t.Fatalf("coder rollback affected reviewer: %q", got)
    }
    controller.Record(canary843Evidence(CanaryOutcome{Role: "reviewer", Group: "canary"}))
    if got := controller.Apply("qwen", "reviewer", "space-other").Adapter; got != "lora-nightly" {
        t.Fatalf("reviewer could not enter independent canary: %q", got)
    }
    *now = now.Add(301 * time.Second)
    if got := controller.Apply("qwen", "coder", "space-a").Group; got != "stable" {
        t.Fatalf("existing space lost stable pin after cooldown: %q", got)
    }
    if got := controller.Apply("qwen", "coder", "space-new").Adapter; got != "lora-nightly" {
        t.Fatalf("cooldown did not permit new-space canary: %q", got)
    }
}

func Test843_ContractFailuresAreErrorsAndIncompleteIsNotHealthy(t *testing.T) {
    controller, now := canary843Controller(t, "")
    canary843SeedStable(t, controller, "coder")
    controller.Record(canary843Evidence(CanaryOutcome{Group: "canary"}))
    *now = now.Add(31 * time.Second)
    canary843SeedStable(t, controller, "coder")
    controller.Record(canary843Evidence(CanaryOutcome{Group: "canary", Timestamp: *now, FailureKind: "structured_output"}))
    *now = now.Add(time.Second)
    controller.Record(canary843Evidence(CanaryOutcome{Group: "canary", Timestamp: *now, FailureKind: "harness"}))
    if got := controller.Status()[0].State; got != CanaryRolledBack {
        t.Fatalf("contract failures did not roll back: %q", got)
    }
    other, otherNow := canary843Controller(t, "")
    canary843SeedStable(t, other, "coder")
    for i := 0; i < 2; i++ {
        other.Record(CanaryOutcome{Model: "qwen", Role: "coder", Adapter: "lora-nightly", Group: "canary"})
    }
    *otherNow = otherNow.Add(31 * time.Second)
    if got := other.Status()[0].State; got != CanaryHold {
        t.Fatalf("incomplete evidence became healthy: %q", got)
    }
}

func Test843_CooldownStartsFreshEvidenceGeneration(t *testing.T) {
    controller, now := canary843Controller(t, "")
    controller.cfg.WindowSeconds = 600
    controller.Record(canary843Evidence(CanaryOutcome{Group: "canary"}))
    canary843SeedStable(t, controller, "coder")
    *now = now.Add(31 * time.Second)
    for i := 0; i < 2; i++ {
        controller.Record(canary843Evidence(CanaryOutcome{Group: "canary", Error: true, Timestamp: *now}))
    }
    status := controller.Status()[0]
    if !status.RolledBack || status.Generation != 1 {
        t.Fatalf("initial breach did not roll back exactly once: %+v", status)
    }
    *now = now.Add(301 * time.Second)
    if got := controller.Apply("qwen", "coder", "space-new"); got.Group != "canary" || got.Generation != 2 {
        t.Fatalf("cooldown reused prior evidence: %+v", got)
    }
    status = controller.Status()[0]
    if status.RolledBack || status.Canary.Samples != 0 || status.Stable.Samples != 0 {
        t.Fatalf("cooldown evaluated stale evidence and re-rolled back: %+v", status)
    }
}

func Test843_StableTrafficDoesNotPostponeCanaryWarmup(t *testing.T) {
    controller, now := canary843Controller(t, "")
    controller.Record(canary843Evidence(CanaryOutcome{Group: "stable"}))
    started := controller.Status()[0].StartedAt
    for i := 1; i <= 3; i++ {
        *now = now.Add(time.Duration(i) * time.Second)
        controller.Record(canary843Evidence(CanaryOutcome{Group: "stable", Timestamp: *now}))
    }
    if got := controller.Status()[0].StartedAt; !got.Equal(started) {
        t.Fatalf("stable outcomes moved canary warmup from %s to %s", started, got)
    }
}

func Test843_RestoredRoleRequiresMatchingCanaryRegistryEntry(t *testing.T) {
    controller, _ := canary843Controller(t, "")
    controller.Record(canary843Evidence(CanaryOutcome{Group: "canary"}))
    unmanaged := NewCanaryRegistry("")
    if err := unmanaged.Register("other-model", "lora-x", 1, true); err != nil {
        t.Fatal(err)
    }
    controller.registry = unmanaged
    if got := controller.Apply("qwen", "coder", "space-restore"); got.Group != "stable" || got.Adapter != "" {
        t.Fatalf("role restored without authoritative canary entry: %+v", got)
    }
    registry := NewCanaryRegistry("")
    if err := registry.Register("qwen", "lora-v2", 1, true); err != nil {
        t.Fatal(err)
    }
    controller.registry = registry
    if got := controller.Apply("qwen", "coder", "space-restore"); got.Group != "stable" || got.Adapter != "" {
        t.Fatalf("restored role attached mismatched registry revision: %+v", got)
    }
}

func Test843_RoleLabelsAreAllowlistedAndBounded(t *testing.T) {
    controller, _ := canary843Controller(t, "")
    for _, role := range []string{"", "tenant-secret", "TENANT-ID", strings.Repeat("x", 100)} {
        controller.Record(CanaryOutcome{Model: "qwen", Role: role, Adapter: "lora-nightly", Group: "canary", EvidenceComplete: true})
        if got := controller.Apply("qwen", role, "space-role").Group; got != "legacy" {
            t.Fatalf("unallowlisted role did not preserve legacy routing: %q %+v", role, got)
        }
    }
    if len(controller.Status()) != 0 {
        t.Fatalf("unallowlisted role created metrics or state: %+v", controller.Status())
    }
}

func Test843_PersistenceAndDeterministicReplay(t *testing.T) {
    dir := t.TempDir()
    controller, now := canary843Controller(t, dir)
    events := []CanaryOutcome{
        canary843Evidence(CanaryOutcome{Group: "stable"}),
        canary843Evidence(CanaryOutcome{Group: "stable"}),
        canary843Evidence(CanaryOutcome{Group: "canary"}),
        canary843Evidence(CanaryOutcome{Group: "canary"}),
    }
    for _, event := range events {
        controller.Record(event)
    }
    *now = now.Add(31 * time.Second)
    *now = now.Add(time.Second)
    events = append(events,
        canary843Evidence(CanaryOutcome{Group: "canary", Timestamp: now.Add(-time.Second), Error: true}),
        canary843Evidence(CanaryOutcome{Group: "canary", Timestamp: *now, Error: true}),
    )
    for _, event := range events[4:] {
        controller.Record(event)
    }
    restored, _ := canary843Controller(t, dir)
    if err := restored.Load(); err != nil {
        t.Fatalf("load: %v", err)
    }
    if got := restored.Apply("qwen", "coder", "space-replay").Group; got != "stable" {
        t.Fatalf("restored generation did not pin stable: %q", got)
    }
    replayed, _ := canary843Controller(t, "")
    replayed.Replay(events)
    want, _ := json.Marshal(controller.Status())
    got, _ := json.Marshal(replayed.Status())
    if string(want) != string(got) {
        t.Fatalf("replay mismatch:\nwant %s\ngot %s", want, got)
    }
    if _, err := os.Stat(filepath.Join(dir, "canary_rollback.json")); err != nil {
        t.Fatalf("decision state not persisted: %v", err)
    }
}

func Test843_ManualStableOverrideAudited(t *testing.T) {
    controller, _ := canary843Controller(t, "")
    controller.Record(canary843Evidence(CanaryOutcome{Group: "canary"}))
    if err := controller.OverrideStable("qwen", "coder", "operator@example.com", "incident-843"); err != nil {
        t.Fatalf("override: %v", err)
    }
    if got := controller.Apply("qwen", "coder", "space-override").Group; got != "stable" {
        t.Fatalf("manual stable override not enforced: %q", got)
    }
    history := controller.History()
    if len(history) != 1 || history[0].Action != "manual_stable" || history[0].Actor != "operator@example.com" || history[0].Reason != "incident-843" {
        t.Fatalf("audit history missing: %+v", history)
    }
    if err := controller.OverrideStable("qwen", "coder", "", ""); err == nil {
        t.Fatalf("unaudited override accepted")
    }
}

func Test843_OverrideSaveFailureIsVisibleAndNotApplied(t *testing.T) {
    controller, _ := canary843Controller(t, t.TempDir())
    controller.Record(canary843Evidence(CanaryOutcome{Group: "canary"}))
    blocked := filepath.Join(t.TempDir(), "not-a-directory")
    if err := os.WriteFile(blocked, []byte("file"), 0o600); err != nil {
        t.Fatal(err)
    }
    controller.dataDir = blocked
    if err := controller.OverrideStable("qwen", "coder", "operator@example.com", "incident-843"); err == nil {
        t.Fatal("override reported success without durable state")
    }
    status := controller.Status()
    if len(status) != 1 || status[0].ManualStable || status[0].RolledBack {
        t.Fatalf("failed durable override mutated active role state: %+v", status)
    }
    if history := controller.History(); len(history) != 0 {
        t.Fatalf("failed durable override created audit success: %+v", history)
    }
}

func Test843_CorruptLoadedStateFailsClosedToStable(t *testing.T) {
    dir := t.TempDir()
    if err := os.WriteFile(filepath.Join(dir, "canary_rollback.json"), []byte("{corrupt"), 0o600); err != nil {
        t.Fatal(err)
    }
    controller, _ := canary843Controller(t, dir)
    registry := NewCanaryRegistry("")
    if err := registry.Register("qwen", "lora-nightly", 1, true); err != nil {
        t.Fatal(err)
    }
    controller.registry = registry
    if err := controller.Load(); err == nil {
        t.Fatal("corrupt durable state loaded without error")
    }
    _ = controller.Status()
    if got := controller.Apply("qwen", "coder", "space-corrupt"); got.Group != "stable" || got.Adapter != "" {
        t.Fatalf("corrupt durable state allowed canary routing after admin status: %+v", got)
    }
}

func Test843_StickyHitAndStatusTransitionsAreDurable(t *testing.T) {
    dir := t.TempDir()
    controller, now := canary843Controller(t, dir)
    controller.cfg.WarmupSeconds = -1
    controller.cfg.MinimumSamples = 1
    controller.cfg.StableMinimumSamples = 1
    registry := NewCanaryRegistry("")
    if err := registry.Register("qwen", "lora-nightly", 1, true); err != nil {
        t.Fatal(err)
    }
    controller.registry = registry
    if got := controller.Apply("qwen", "coder", "space-durable"); got.Group != "canary" {
        t.Fatalf("initial canary decision = %+v", got)
    }
    canary843SeedStable(t, controller, "coder")
    controller.Record(canary843Evidence(CanaryOutcome{Group: "canary", Error: true, Timestamp: *now}))
    if got := controller.Apply("qwen", "coder", "space-durable"); got.Group != "stable" {
        t.Fatalf("sticky rollback decision = %+v", got)
    }
    blob, err := os.ReadFile(filepath.Join(dir, "canary_rollback.json"))
    if err != nil {
        t.Fatal(err)
    }
    var saved canaryRollbackStateFile
    if err := json.Unmarshal(blob, &saved); err != nil {
        t.Fatal(err)
    }
    stickyKey := canaryRoleKey("qwen", "coder", "lora-nightly") + "\x00space-durable"
    if got := saved.Sticky[stickyKey]; got.Group != "stable" {
        t.Fatalf("sticky-hit stable transition not persisted: %+v", got)
    }
    *now = now.Add(301 * time.Second)
    status := controller.Status()
    if len(status) != 1 || status[0].Generation != 2 || status[0].RolledBack {
        t.Fatalf("cooldown did not expire during status evaluation: %+v", status)
    }
    restored, _ := canary843Controller(t, dir)
    restored.nowFn = controller.nowFn
    if err := restored.Load(); err != nil {
        t.Fatal(err)
    }
    restoredStatus := restored.Status()
    if len(restoredStatus) != 1 || restoredStatus[0].Generation != 2 || restoredStatus[0].RolledBack {
        t.Fatalf("status-driven cooldown transition was not durable: %+v", restoredStatus)
    }
}

func Test843_LoadPreservesStateAcrossDisabledRestartAndRoleHotReload(t *testing.T) {
    dir := t.TempDir()
    controller, _ := canary843Controller(t, dir)
    controller.Record(canary843Evidence(CanaryOutcome{Group: "canary"}))

    restored := NewCanaryRollbackController(config.CanaryRollbackConfig{}, dir)
    restored.nowFn = func() time.Time { return controller.nowFn().Add(31 * time.Second) }
    if err := restored.Load(); err != nil {
        t.Fatal(err)
    }
    restored.UpdateConfig(config.CanaryRollbackConfig{Enabled: true, WarmupSeconds: -1, Roles: []string{"coder"}})
    status := restored.Status()
    if len(status) != 1 || status[0].Canary.Samples != 1 {
        t.Fatalf("disabled restart or role reload dropped durable evidence: %+v", status)
    }
}

func Test843_ReplayRestoresClockForSubsequentRealOutcomes(t *testing.T) {
    controller, now := canary843Controller(t, "")
    eventTime := now.Add(-time.Hour)
    controller.Replay([]CanaryOutcome{canary843Evidence(CanaryOutcome{Group: "canary", Timestamp: eventTime})})
    controller.Record(CanaryOutcome{Model: "qwen", Role: "coder", Adapter: "lora-nightly", Group: "canary", EvidenceComplete: true})
    state := controller.roles[canaryRoleKey("qwen", "coder", "lora-nightly")]
    if state == nil || len(state.Events) != 1 {
        t.Fatalf("real outcome after replay missing: %+v", state)
    }
    if got := state.Events[0].Timestamp; !got.Equal(now.Truncate(time.Millisecond)) {
        t.Fatalf("post-replay outcome timestamp = %s, want controller clock %s", got, now)
    }
}

func Test843_HotReloadUpdatesControllerWithoutDroppingDurableState(t *testing.T) {
    cfg := &config.ConfigSnapshot{Config: config.DefaultConfig()}
    cfg.Config.Routing.CanaryRollback = config.CanaryRollbackConfig{
        Enabled: true, DryRun: false, Roles: []string{"coder"}, MinimumSamples: 1, StableMinimumSamples: 1,
    }
    engine := NewEngine(cfg, hardware.NewCollector(&cfg.Config.Hardware))
    controller := engine.CanaryRollback()
    controller.Record(canary843Evidence(CanaryOutcome{Group: "canary", Timestamp: time.Now()}))
    reloaded := &config.ConfigSnapshot{Config: config.DefaultConfig(), Version: 2}
    reloaded.Config.Routing.CanaryRollback = config.CanaryRollbackConfig{
        Enabled: false, DryRun: true, Roles: []string{"reviewer"}, MinimumSamples: 9, StableMinimumSamples: 8,
    }
    reloaded.Config.HotReload.BreakerDrainTimeout = time.Millisecond
    engine.DrainAndApply(reloaded)
    if engine.CanaryRollback() != controller {
        t.Fatal("hot reload replaced controller-owned durable state")
    }
    if controller.cfg.Enabled || !controller.cfg.DryRun || controller.cfg.MinimumSamples != 9 || len(controller.cfg.Roles) != 1 || controller.cfg.Roles[0] != "reviewer" {
        t.Fatalf("hot reload did not reach rollback controller: %+v", controller.cfg)
    }
    if len(controller.roles) != 1 {
        t.Fatalf("hot reload dropped persisted role evidence: %+v", controller.Status())
    }
    for _, state := range controller.roles {
        if len(state.Events) != 1 {
            t.Fatalf("hot reload dropped persisted role events: %+v", state.Events)
        }
    }
}

func Test843_AdapterRevisionHasIndependentRoleState(t *testing.T) {
    controller, _ := canary843Controller(t, "")
    controller.cfg.WarmupSeconds = -1
    controller.Record(canary843Evidence(CanaryOutcome{Group: "canary", Adapter: "lora-v1"}))
    controller.Record(canary843Evidence(CanaryOutcome{Group: "canary", Adapter: "lora-v2"}))
    controller.Record(canary843Evidence(CanaryOutcome{Group: "stable", Adapter: "lora-v2"}))
    status := controller.Status()
    if len(status) != 2 {
        t.Fatalf("adapter revisions were mixed into one role state: %+v", status)
    }
    seen := map[string]CanaryRoleStatus{}
    for _, item := range status {
        seen[item.Adapter] = item
    }
    if seen["lora-v1"].Canary.Samples != 1 || seen["lora-v2"].Canary.Samples != 1 || seen["lora-v2"].Stable.Samples != 1 {
        t.Fatalf("adapter revision evidence not isolated: %+v", status)
    }
}

func Test843_StableSampledOutRoleProducesControlAttribution(t *testing.T) {
    cfg := &config.ConfigSnapshot{Config: config.DefaultConfig()}
    cfg.Config.Routing.Canary.Enabled = true
    cfg.Config.Routing.CanaryRollback = config.CanaryRollbackConfig{
        Enabled: true, Roles: []string{"coder"}, MinimumSamples: 1, StableMinimumSamples: 1,
    }
    cfg.Config.Routing.TokenThreshold = 1 << 30
    engine := NewEngine(cfg, hardware.NewCollector(&cfg.Config.Hardware))
    engine.SetLocalReady(true)
    engine.SetLocalModels(func() map[string]bool { return map[string]bool{"qwen": true} })
    if err := engine.Canary().Register("qwen", "lora-nightly", 0.01, true); err != nil {
        t.Fatal(err)
    }
    stableSpace := ""
    for i := 0; i < 10000; i++ {
        candidate := "stable-space-" + strings.Repeat("x", i+1)
        if !canarySample("qwen", candidate, 0.01) {
            stableSpace = candidate
            break
        }
    }
    if stableSpace == "" {
        t.Fatal("no stable sampled-out space found")
    }
    ctx := tokenizer.WithTokenBudget(config.WithSnapshot(context.Background(), cfg), tokenizer.TokenBudget{TotalBudget: 20})
    decision := engine.Decide(ctx, &RouteRequest{Model: "qwen", Role: "coder", SpaceID: stableSpace})
    if decision.Backend != LocalBackend || decision.Adapter != "" || decision.CanaryAdapter != "lora-nightly" || decision.CanaryGroup != "stable" || decision.Role != "coder" {
        t.Fatalf("stable sampled-out request lacks role control attribution: %+v", decision)
    }
    status := engine.CanaryRollback().Status()
    if len(status) != 1 || status[0].Role != "coder" || status[0].Adapter != "lora-nightly" {
        t.Fatalf("stable control did not create role state during routing: %+v", status)
    }
}

func Test843_EngineRoleScopedStableAndCanaryConsistency(t *testing.T) {
    cfg := &config.ConfigSnapshot{Config: config.DefaultConfig()}
    cfg.Config.Routing.Canary.Enabled = true
    cfg.Config.Routing.CanaryRollback = config.CanaryRollbackConfig{
        Enabled: true,
        ErrorRateThreshold: 0.10,
        TimeoutRateThreshold: 0.05,
        WindowSeconds: 60,
        CooldownSeconds: 300,
        WarmupSeconds: 1,
        MinimumSamples: 1,
        StableMinimumSamples: 1,
        Roles: []string{"coder"},
    }
    cfg.Config.Routing.TokenThreshold = 1 << 30
    engine := NewEngine(cfg, hardware.NewCollector(&cfg.Config.Hardware))
    engine.SetLocalReady(true)
    engine.SetLocalModels(func() map[string]bool { return map[string]bool{"qwen": true} })
    if err := engine.Canary().Register("qwen", "lora-nightly", 1, true); err != nil {
        t.Fatalf("register: %v", err)
    }
    ctx := tokenizer.WithTokenBudget(config.WithSnapshot(context.Background(), cfg), tokenizer.TokenBudget{TotalBudget: 20})
    decide := func(role string) *RouteDecision {
        return engine.Decide(ctx, &RouteRequest{Model: "qwen", Role: role, SpaceID: "space-role"})
    }
    if got := decide("coder"); got.Adapter != "lora-nightly" || got.CanaryGroup != "canary" {
        t.Fatalf("canary decision missing role attribution: %+v", got)
    }
    stableOutcome := canary843Evidence(CanaryOutcome{Group: "stable", Timestamp: time.Now()})
    engine.RecordCanaryOutcome(stableOutcome)
    engine.canaryRollback.nowFn = func() time.Time { return time.Now().Add(2 * time.Second) }
    engine.RecordCanaryOutcome(canary843Evidence(CanaryOutcome{Group: "canary", Timestamp: time.Now().Add(time.Second), Error: true}))
    if got := decide("coder"); got.Adapter != "" || got.CanaryGroup != "stable" || got.CanaryGeneration == 0 {
        t.Fatalf("engine did not atomically restore stable: %+v", got)
    }
    if got := decide("reviewer"); got.Adapter != "lora-nightly" {
        t.Fatalf("unallowlisted role affected global canary behavior: %+v", got)
    }
}
