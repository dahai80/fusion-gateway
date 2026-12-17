package router

import (
    "encoding/json"
    "fmt"
    "log/slog"
    "math"
    "os"
    "path/filepath"
    "regexp"
    "sort"
    "strings"
    "sync"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
)

const (
    CanaryDisabled = "DISABLED"
    CanaryDryRun = "DRY_RUN"
    CanaryWarmup = "WARMUP"
    CanaryObserve = "OBSERVE"
    CanaryHold = "HOLD"
    CanaryRolledBack = "ROLLED_BACK"
    CanaryPromoted = "PROMOTED"
)

const (
    canaryRollbackHistoryLimit = 256
    canaryRoleMaxLength = 64
    canaryStickyLimit = 4096
)

var canaryRoleLabelPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

type CanaryOutcome struct {
    Model string `json:"model"`
    Role string `json:"role"`
    Adapter string `json:"adapter"`
    Group string `json:"group"`
    Timestamp time.Time `json:"timestamp"`
    Error bool `json:"error,omitempty"`
    Timeout bool `json:"timeout,omitempty"`
    FailureKind string `json:"failure_kind,omitempty"`
    EvidenceComplete bool `json:"evidence_complete"`
    ErrorRate float64 `json:"error_rate,omitempty"`
    TimeoutRate float64 `json:"timeout_rate,omitempty"`
}

type CanaryDecision struct {
    Adapter string `json:"adapter"`
    Group string `json:"group"`
    Generation uint64 `json:"generation"`
    Reason string `json:"reason"`
}

type CanaryWindowMetrics struct {
    Samples int `json:"samples"`
    Errors int `json:"errors"`
    Timeouts int `json:"timeouts"`
    ErrorRate float64 `json:"error_rate"`
    TimeoutRate float64 `json:"timeout_rate"`
}

type CanaryRoleStatus struct {
    Model string `json:"model"`
    Role string `json:"role"`
    Adapter string `json:"adapter"`
    State string `json:"state"`
    Reason string `json:"reason"`
    Generation uint64 `json:"generation"`
    RolledBack bool `json:"rolled_back"`
    ManualStable bool `json:"manual_stable"`
    CooldownUntil time.Time `json:"cooldown_until,omitempty"`
    StartedAt time.Time `json:"started_at"`
    UpdatedAt time.Time `json:"updated_at"`
    Canary CanaryWindowMetrics `json:"canary"`
    Stable CanaryWindowMetrics `json:"stable"`
}

type CanaryRollbackRecord struct {
    Timestamp time.Time `json:"timestamp"`
    Model string `json:"model"`
    Role string `json:"role"`
    Adapter string `json:"adapter"`
    Action string `json:"action"`
    Reason string `json:"reason"`
    Generation uint64 `json:"generation"`
    Actor string `json:"actor,omitempty"`
    Applied bool `json:"applied"`
    Canary CanaryWindowMetrics `json:"canary"`
    Stable CanaryWindowMetrics `json:"stable"`
}

type canaryRoleState struct {
    Model string `json:"model"`
    Role string `json:"role"`
    Adapter string `json:"adapter"`
    Generation uint64 `json:"generation"`
    State string `json:"state"`
    Reason string `json:"reason"`
    RolledBack bool `json:"rolled_back"`
    ManualStable bool `json:"manual_stable"`
    CooldownUntil time.Time `json:"cooldown_until,omitempty"`
    StartedAt time.Time `json:"started_at"`
    UpdatedAt time.Time `json:"updated_at"`
    LastCanaryAt time.Time `json:"last_canary_at"`
    Events []CanaryOutcome `json:"events"`
}

type canaryRollbackStateFile struct {
    Version int `json:"version"`
    Roles []*canaryRoleState `json:"roles"`
    Sticky map[string]CanaryDecision `json:"sticky"`
    History []CanaryRollbackRecord `json:"history"`
}

type CanaryRollbackController struct {
    mu sync.Mutex
    cfg config.CanaryRollbackConfig
    roles map[string]*canaryRoleState
    sticky map[string]CanaryDecision
    history []CanaryRollbackRecord
    dataDir string
    registry *CanaryRegistry
    nowFn func() time.Time
    replayClock func() time.Time
    loadErr error
    persistenceErr error
}

func NewCanaryRollbackController(cfg config.CanaryRollbackConfig, dataDir string) *CanaryRollbackController {
    return &CanaryRollbackController{
        cfg: cfg,
        roles: make(map[string]*canaryRoleState),
        sticky: make(map[string]CanaryDecision),
        history: []CanaryRollbackRecord{},
        dataDir: dataDir,
        nowFn: time.Now,
    }
}

func newCanaryRollbackController(e *Engine, cfg *config.ConfigSnapshot) *CanaryRollbackController {
    controller := NewCanaryRollbackController(cfg.Config.Routing.CanaryRollback, cfg.Config.Store.DataDir)
    controller.registry = e.canary
    if err := controller.Load(); err != nil {
        slog.Error("canary rollback state load failed; rollback state unavailable", "error", err)
    }
    return controller
}

func canaryRoleKey(model, role, adapter string) string {
    return model + "\x00" + role + "\x00" + adapter
}

func (c *CanaryRollbackController) normalizeRole(role string) string {
    role = strings.ToLower(strings.TrimSpace(role))
    if len(role) == 0 || len(role) > canaryRoleMaxLength || !canaryRoleLabelPattern.MatchString(role) {
        return ""
    }
    for _, allowed := range c.cfg.Roles {
        if role == strings.ToLower(strings.TrimSpace(allowed)) {
            return role
        }
    }
    return ""
}

func (c *CanaryRollbackController) duration(seconds int, fallback time.Duration) time.Duration {
    if seconds < 0 {
        return 0
    }
    if seconds == 0 {
        return fallback
    }
    return time.Duration(seconds) * time.Second
}

func (c *CanaryRollbackController) warmupDuration() time.Duration {
    return c.duration(c.cfg.WarmupSeconds, 30*time.Second)
}

func (c *CanaryRollbackController) windowDuration() time.Duration {
    return c.duration(c.cfg.WindowSeconds, 60*time.Second)
}

func (c *CanaryRollbackController) cooldownDuration() time.Duration {
    return c.duration(c.cfg.CooldownSeconds, 300*time.Second)
}

func (c *CanaryRollbackController) minimumSamples() int {
    if c.cfg.MinimumSamples < 1 {
        return 20
    }
    return c.cfg.MinimumSamples
}

func (c *CanaryRollbackController) stableMinimumSamples() int {
    if c.cfg.StableMinimumSamples < 1 {
        return 20
    }
    return c.cfg.StableMinimumSamples
}

func (c *CanaryRollbackController) Record(event CanaryOutcome) {
    c.mu.Lock()
    defer c.mu.Unlock()
    if c.replayClock != nil {
        c.nowFn = c.replayClock
        c.replayClock = nil
    }
    c.recordLocked(event, true)
}

func (c *CanaryRollbackController) stateForLocked(model, role, adapter string, create bool) *canaryRoleState {
    if adapter == "" {
        var latest *canaryRoleState
        for _, candidate := range c.roles {
            if candidate.Model == model && candidate.Role == role && (latest == nil || candidate.UpdatedAt.After(latest.UpdatedAt)) {
                latest = candidate
            }
        }
        if latest != nil {
            return latest
        }
        if entry := c.entry(model); entry != nil {
            adapter = entry.Adapter
        }
    }
    key := canaryRoleKey(model, role, adapter)
    if state := c.roles[key]; state != nil {
        return state
    }
    if !create {
        return nil
    }
    now := c.nowFn()
    state := &canaryRoleState{
        Model: model, Role: role, Adapter: adapter,
        StartedAt: now, UpdatedAt: now, Events: []CanaryOutcome{},
    }
    c.roles[key] = state
    return state
}

func (c *CanaryRollbackController) recordLocked(event CanaryOutcome, persist bool) {
    if !c.cfg.Enabled {
        return
    }
    event.Role = c.normalizeRole(event.Role)
    if event.Role == "" || event.Model == "" || (event.Group != "canary" && event.Group != "stable") {
        slog.Warn("canary outcome rejected", "model", event.Model, "group", event.Group, "reason", "unallowlisted_role_or_invalid_group")
        return
    }
    now := c.nowFn()
    if event.Timestamp.IsZero() {
        event.Timestamp = now
    }
    event.Timestamp = event.Timestamp.Truncate(time.Millisecond)
    state := c.stateForLocked(event.Model, event.Role, event.Adapter, true)
    if state == nil {
        return
    }
    event.Adapter = state.Adapter
    if len(state.Events) == 0 {
        state.StartedAt = event.Timestamp
        state.UpdatedAt = event.Timestamp
    }
    if event.Group == "canary" && event.Adapter == "" {
        slog.Warn("canary outcome rejected for unknown adapter", "model", event.Model, "role", event.Role)
        return
    }
    if event.Group == "canary" {
        if event.Timestamp.After(state.LastCanaryAt) {
            state.LastCanaryAt = event.Timestamp
        }
        if state.StartedAt.IsZero() {
            state.StartedAt = event.Timestamp
        }
    }
    state.Events = append(state.Events, event)
    c.pruneLocked(state, now)

    c.evaluateLocked(state, now)
    if persist {
        c.persistLocked()
    }
}

func (c *CanaryRollbackController) pruneLocked(state *canaryRoleState, now time.Time) {
    cutoff := now.Add(-c.windowDuration())
    kept := state.Events[:0]
    for _, event := range state.Events {
        if event.Timestamp.After(cutoff) && !event.Timestamp.After(now) {
            kept = append(kept, event)
        }
    }
    state.Events = kept
}

func canaryMetrics(events []CanaryOutcome, group string, settledAt time.Time) (CanaryWindowMetrics, bool) {
    metrics := CanaryWindowMetrics{}
    valid := true
    for _, event := range events {
        if event.Group != group || (group == "canary" && event.Timestamp.Before(settledAt)) {
            continue
        }
        if math.IsNaN(event.ErrorRate) || math.IsInf(event.ErrorRate, 0) || math.IsNaN(event.TimeoutRate) || math.IsInf(event.TimeoutRate, 0) {
            valid = false
            continue
        }
        if event.ErrorRate < 0 || event.ErrorRate > 1 || event.TimeoutRate < 0 || event.TimeoutRate > 1 {
            valid = false
            continue
        }
        if !event.EvidenceComplete {
            valid = false
            continue
        }
        metrics.Samples++
        if event.Error || event.FailureKind != "" {
            metrics.Errors++
        }
        if event.Timeout {
            metrics.Timeouts++
        }
    }
    if metrics.Samples > 0 {
        metrics.ErrorRate = float64(metrics.Errors) / float64(metrics.Samples)
        metrics.TimeoutRate = float64(metrics.Timeouts) / float64(metrics.Samples)
    }
    return metrics, valid
}

func (c *CanaryRollbackController) evaluateLocked(state *canaryRoleState, now time.Time) {
    state.UpdatedAt = now
    canary, stable, valid, reason := c.evidenceLocked(state, now)
    if state.ManualStable {
        state.State = CanaryRolledBack
        state.RolledBack = true
        state.Reason = "manual stable override"
        return
    }
    if state.RolledBack {
        if now.Before(state.CooldownUntil) {
            state.State = CanaryRolledBack
            return
        }
        state.RolledBack = false
        state.CooldownUntil = time.Time{}
        state.Events = nil
        state.StartedAt = now
        state.State = CanaryWarmup
        state.Reason = "cooldown elapsed; warmup restarted"
        state.Generation++
        canary, stable, valid, reason = c.evidenceLocked(state, now)
        c.appendHistoryLocked(state, "cooldown_expired", state.Reason, true, canary, stable)
    }
    if c.cfg.DryRun {
        state.State = CanaryDryRun
    } else if now.Before(state.StartedAt.Add(c.warmupDuration())) {
        state.State = CanaryWarmup
        state.Reason = "warmup samples recorded but excluded"
    } else {
        state.State = CanaryHold
        state.Reason = reason
        if valid && canary.Samples >= c.minimumSamples() && stable.Samples >= c.stableMinimumSamples() {
            state.State = CanaryObserve
            state.Reason = "settled evidence below thresholds"
        }
    }
    breach := valid && canary.Samples >= c.minimumSamples() && stable.Samples >= c.stableMinimumSamples() &&
        (canary.ErrorRate > c.cfg.ErrorRateThreshold || canary.TimeoutRate > c.cfg.TimeoutRateThreshold)
    if !breach {
        return
    }
    reason = fmt.Sprintf("error_rate=%.4f timeout_rate=%.4f", canary.ErrorRate, canary.TimeoutRate)
    if c.cfg.DryRun {
        c.appendHistoryLocked(state, "would_rollback", reason, false, canary, stable)
        state.Reason = reason
        return
    }
    state.RolledBack = true
    state.State = CanaryRolledBack
    state.Reason = reason
    state.CooldownUntil = now.Add(c.cooldownDuration())
    state.Generation++
    c.appendHistoryLocked(state, "rollback", reason, true, canary, stable)
    slog.Warn("canary role rolled back to stable", "model", state.Model, "role", state.Role,
        "adapter", state.Adapter, "generation", state.Generation, "reason", reason,
        "cooldown_until", state.CooldownUntil)
}

func (c *CanaryRollbackController) evidenceLocked(state *canaryRoleState, now time.Time) (CanaryWindowMetrics, CanaryWindowMetrics, bool, string) {
    settledAt := state.StartedAt.Add(c.warmupDuration())
    canary, canaryValid := canaryMetrics(state.Events, "canary", settledAt)
    stable, stableValid := canaryMetrics(state.Events, "stable", time.Time{})
    valid := canaryValid && stableValid
    switch {
    case !valid:
        return canary, stable, false, "invalid or incomplete evidence"
    case canary.Samples == 0:
        return canary, stable, false, "empty or stale canary evidence"
    case stable.Samples == 0:
        return canary, stable, false, "stable control baseline missing"
    case canary.Samples < c.minimumSamples() || stable.Samples < c.stableMinimumSamples():
        return canary, stable, false, "below minimum settled samples"
    default:
        return canary, stable, true, "settled evidence available"
    }
}

func (c *CanaryRollbackController) appendHistoryLocked(state *canaryRoleState, action, reason string, applied bool, canary, stable CanaryWindowMetrics) {
    last := len(c.history) - 1
    if last >= 0 && c.history[last].Action == action && canaryRoleKey(c.history[last].Model, c.history[last].Role, c.history[last].Adapter) == canaryRoleKey(state.Model, state.Role, state.Adapter) && c.history[last].Generation == state.Generation {
        return
    }
    c.history = append(c.history, CanaryRollbackRecord{
        Timestamp: c.nowFn(), Model: state.Model, Role: state.Role, Adapter: state.Adapter,
        Action: action, Reason: reason, Generation: state.Generation, Applied: applied,
        Canary: canary, Stable: stable,
    })
    if len(c.history) > canaryRollbackHistoryLimit {
        c.history = append([]CanaryRollbackRecord(nil), c.history[len(c.history)-canaryRollbackHistoryLimit:]...)
    }
}

func (c *CanaryRollbackController) Apply(model, role, stickyKey string) CanaryDecision {
    c.mu.Lock()
    defer c.mu.Unlock()
    role = c.normalizeRole(role)
    if role == "" {
        return CanaryDecision{Group: "legacy", Reason: "unallowlisted_role"}
    }
    if !c.cfg.Enabled {
        return CanaryDecision{Group: "legacy", Reason: "role_rollback_not_applicable"}
    }
    if c.loadErr != nil || c.persistenceErr != nil {
        return CanaryDecision{Group: "stable", Reason: "persistence_unavailable"}
    }
    state := c.stateForLocked(model, role, "", false)
    if state == nil {
        entry := c.entry(model)
        if entry == nil {
            return CanaryDecision{Group: "legacy", Reason: "role_not_observed"}
        }
        state = c.stateForLocked(model, role, entry.Adapter, true)
    }
    now := c.nowFn()
    c.pruneLocked(state, now)
    c.evaluateLocked(state, now)
    if c.registry != nil {
        if entry := c.entry(model); entry == nil || entry.Adapter != state.Adapter {
            return CanaryDecision{Adapter: "", Group: "stable", Generation: state.Generation, Reason: "canary adapter not authorized by registry"}
        }
    }
    key := canaryRoleKey(model, role, state.Adapter) + "\x00" + stickyKey
    if stickyKey != "" {
        if pinned, ok := c.sticky[key]; ok {
            if state.RolledBack {
                pinned.Adapter = ""
                pinned.Group = "stable"
                pinned.Reason = state.Reason
            }
            pinned.Generation = state.Generation
            c.sticky[key] = pinned
            c.persistLocked()
            return pinned
        }
    }
    decision := CanaryDecision{Adapter: state.Adapter, Group: "canary", Generation: state.Generation, Reason: state.Reason}
    if state.RolledBack {
        decision.Adapter = ""
        decision.Group = "stable"
    }
    if stickyKey != "" {
        c.sticky[key] = decision
        if len(c.sticky) > canaryStickyLimit {
            for key := range c.sticky {
                delete(c.sticky, key)
                break
            }
        }
    }
    c.persistLocked()
    return decision
}

func (c *CanaryRollbackController) Evaluate(model, role, adapter string) CanaryRoleStatus {
    c.mu.Lock()
    defer c.mu.Unlock()
    state := c.stateForLocked(model, c.normalizeRole(role), adapter, false)
    if state == nil {
        return CanaryRoleStatus{Model: model, Role: role, Adapter: adapter, State: CanaryHold, Reason: "empty evidence"}
    }
    now := c.nowFn()
    c.pruneLocked(state, now)
    c.evaluateLocked(state, now)
    c.persistLocked()
    return c.statusLocked(state, now)
}

func (c *CanaryRollbackController) statusLocked(state *canaryRoleState, now time.Time) CanaryRoleStatus {
    canary, stable, _, _ := c.evidenceLocked(state, now)
    return CanaryRoleStatus{
        Model: state.Model, Role: state.Role, Adapter: state.Adapter, State: state.State,
        Reason: state.Reason, Generation: state.Generation, RolledBack: state.RolledBack,
        ManualStable: state.ManualStable, CooldownUntil: state.CooldownUntil, StartedAt: state.StartedAt,
        UpdatedAt: state.UpdatedAt, Canary: canary, Stable: stable,
    }
}

func (c *CanaryRollbackController) Status() []CanaryRoleStatus {
    c.mu.Lock()
    defer c.mu.Unlock()
    result := make([]CanaryRoleStatus, 0, len(c.roles))
    now := c.nowFn()
    for _, state := range c.roles {
        c.pruneLocked(state, now)
        c.evaluateLocked(state, now)
        result = append(result, c.statusLocked(state, now))
    }
    sort.Slice(result, func(i, j int) bool {
        if result[i].Model == result[j].Model {
            if result[i].Role == result[j].Role {
                return result[i].Adapter < result[j].Adapter
            }
            return result[i].Role < result[j].Role
        }
        return result[i].Model < result[j].Model
    })
    c.persistLocked()
    return result
}

func (c *CanaryRollbackController) History() []CanaryRollbackRecord {
    c.mu.Lock()
    defer c.mu.Unlock()
    return append([]CanaryRollbackRecord(nil), c.history...)
}

func (c *CanaryRollbackController) UpdateConfig(cfg config.CanaryRollbackConfig) {
    c.mu.Lock()
    defer c.mu.Unlock()
    c.cfg = cfg
    slog.Info("canary rollback config updated", "enabled", cfg.Enabled, "dry_run", cfg.DryRun, "roles", len(cfg.Roles))
}

func (c *CanaryRollbackController) RecordCanaryOutcome(event CanaryOutcome) {
    c.Record(event)
}

func (e *Engine) RecordCanaryOutcome(event CanaryOutcome) {
    if e.canaryRollback != nil {
        e.canaryRollback.Record(event)
    }
}

func (e *Engine) CanaryRollback() *CanaryRollbackController {
    return e.canaryRollback
}

func (c *CanaryRollbackController) entry(model string) *CanaryEntry {
    if c.registry == nil {
        return nil
    }
    return c.registry.Entry(model)
}

func (c *CanaryRollbackController) OverrideStable(model, role, actor, reason string) error {
    c.mu.Lock()
    defer c.mu.Unlock()
    if !c.cfg.Enabled {
        return fmt.Errorf("canary rollback disabled")
    }
    role = c.normalizeRole(role)
    actor = strings.TrimSpace(actor)
    reason = strings.TrimSpace(reason)
    if role == "" || strings.TrimSpace(model) == "" || actor == "" || reason == "" || len(actor) > 256 || len(reason) > 1024 {
        return fmt.Errorf("model, allowlisted role, bounded actor, and reason are required")
    }
    state := c.stateForLocked(model, role, "", false)
    if state == nil {
        entry := c.entry(model)
        if entry == nil {
            return fmt.Errorf("canary role not observed")
        }
        state = c.stateForLocked(model, role, entry.Adapter, true)
    }
    key := canaryRoleKey(model, role, state.Adapter)
    previous, existed := c.roles[key]
    var previousCopy *canaryRoleState
    if existed {
        copy := *previous
        copy.Events = append([]CanaryOutcome(nil), previous.Events...)
        previousCopy = &copy
    }
    previousHistory := append([]CanaryRollbackRecord(nil), c.history...)
    state.Generation++
    state.RolledBack = true
    state.ManualStable = true
    state.State = CanaryRolledBack
    state.Reason = "manual stable override"
    state.CooldownUntil = time.Time{}
    c.appendHistoryLocked(state, "manual_stable", reason, true, CanaryWindowMetrics{}, CanaryWindowMetrics{})
    c.history[len(c.history)-1].Actor = actor
    if err := c.persistLocked(); err != nil {
        if existed {
            c.roles[key] = previousCopy
        } else {
            delete(c.roles, key)
        }
        c.history = previousHistory
        return fmt.Errorf("persist canary rollback override: %w", err)
    }
    slog.Warn("canary manually pinned to stable", "model", model, "role", role, "actor", actor, "reason", reason, "generation", state.Generation)
    return nil
}

func (c *CanaryRollbackController) Replay(events []CanaryOutcome) {
    c.mu.Lock()
    defer c.mu.Unlock()
    c.roles = make(map[string]*canaryRoleState)
    c.sticky = make(map[string]CanaryDecision)
    c.history = []CanaryRollbackRecord{}
    ordered := append([]CanaryOutcome(nil), events...)
    sort.SliceStable(ordered, func(i, j int) bool {
        return ordered[i].Timestamp.Before(ordered[j].Timestamp)
    })
    previousNow := c.nowFn
    c.replayClock = nil
    lastTimestamp := time.Time{}
    for _, event := range ordered {
        recordTime := event.Timestamp
        if recordTime.IsZero() {
            recordTime = previousNow()
        }
        lastTimestamp = recordTime
        c.nowFn = func() time.Time { return recordTime }
        c.recordLocked(event, false)
    }
    if !lastTimestamp.IsZero() {
        c.nowFn = func() time.Time { return lastTimestamp }
        c.replayClock = previousNow
    } else {
        c.nowFn = previousNow
    }
}

func (c *CanaryRollbackController) persistLocked() error {
    if c.loadErr != nil {
        c.persistenceErr = c.loadErr
        return c.loadErr
    }
    if c.dataDir == "" {
        c.persistenceErr = nil
        return nil
    }
    fail := func(operation string, err error) error {
        wrapped := fmt.Errorf("%s: %w", operation, err)
        c.persistenceErr = wrapped
        slog.Error("canary rollback state persistence failed", "operation", operation, "error", err)
        return wrapped
    }
    if err := os.MkdirAll(c.dataDir, 0o700); err != nil {
        return fail("create state directory", err)
    }
    state := canaryRollbackStateFile{Version: 1, Roles: make([]*canaryRoleState, 0, len(c.roles)), Sticky: c.sticky, History: c.history}
    for _, role := range c.roles {
        state.Roles = append(state.Roles, role)
    }
    sort.Slice(state.Roles, func(i, j int) bool {
        return canaryRoleKey(state.Roles[i].Model, state.Roles[i].Role, state.Roles[i].Adapter) < canaryRoleKey(state.Roles[j].Model, state.Roles[j].Role, state.Roles[j].Adapter)
    })
    blob, err := json.MarshalIndent(state, "", "    ")
    if err != nil {
        return fail("marshal state", err)
    }
    path := filepath.Join(c.dataDir, "canary_rollback.json")
    if err := os.WriteFile(path+".tmp", blob, 0o600); err != nil {
        return fail("write state", err)
    }
    if err := os.Rename(path+".tmp", path); err != nil {
        return fail("replace state", err)
    }
    c.persistenceErr = nil
    return nil
}

func (c *CanaryRollbackController) Load() error {
    if c.dataDir == "" {
        return nil
    }
    blob, err := os.ReadFile(filepath.Join(c.dataDir, "canary_rollback.json"))
    if os.IsNotExist(err) {
        return nil
    }
    if err != nil {
        c.mu.Lock()
        c.loadErr = fmt.Errorf("read state: %w", err)
        c.persistenceErr = c.loadErr
        c.mu.Unlock()
        return err
    }
    var state canaryRollbackStateFile
    if err := json.Unmarshal(blob, &state); err != nil {
        c.mu.Lock()
        c.loadErr = fmt.Errorf("decode state: %w", err)
        c.persistenceErr = c.loadErr
        c.mu.Unlock()
        return err
    }
    c.mu.Lock()
    defer c.mu.Unlock()
    c.roles = make(map[string]*canaryRoleState)
    for _, role := range state.Roles {
        if role != nil && len(role.Role) > 0 && len(role.Role) <= canaryRoleMaxLength && canaryRoleLabelPattern.MatchString(role.Role) {
            c.roles[canaryRoleKey(role.Model, role.Role, role.Adapter)] = role
        }
    }
    c.sticky = make(map[string]CanaryDecision, len(state.Sticky))
    for key, decision := range state.Sticky {
        c.sticky[key] = decision
    }
    c.history = append([]CanaryRollbackRecord(nil), state.History...)
    c.loadErr = nil
    c.persistenceErr = nil
    slog.Info("canary rollback state loaded", "roles", len(c.roles), "sticky", len(c.sticky), "history", len(c.history))
    return nil
}
