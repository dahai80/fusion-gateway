package router

import (
    "crypto/sha256"
    "encoding/binary"
    "encoding/json"
    "log/slog"
    "os"
    "path/filepath"
    "sync"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
)

// CanaryRegistry (#836, dahai80/fusion-trainer#181): nightly-flywheel canary
// adapters. The trainer registers a freshly gated LoRA adapter at a low
// traffic share for a base model; eligible sessions sample into the canary
// and stick there through share changes; promote pins the canary at 100%
// (atomic share flip) and DELETE rolls it back. The registry persists to a
// small JSON state file so gateway restarts keep the split.
//
// Apply is consulted only for decisions that already landed on the local
// fusion-mlx backend — adapters hot-mount per request there and mean nothing
// to cloud backends.
type CanaryRegistry struct {
    mu      sync.Mutex
    entries map[string]*CanaryEntry // key = base model id
    sticky  map[string]*canaryStickyEntry
    maxSticky int
    ttl     time.Duration
    dataDir string
    nowFn   func() time.Time
}

type CanaryEntry struct {
    Model        string    `json:"model"`
    Adapter      string    `json:"adapter"`
    Share        float64   `json:"traffic_share"`
    Sticky       bool      `json:"sticky"`
    RegisteredAt time.Time `json:"registered_at"`
}

type canaryStickyEntry struct {
    Adapter   string
    ExpiresAt time.Time
}

// canaryStateFile is the persisted registry shape (one file, temp+rename).
type canaryStateFile struct {
    Entries []*CanaryEntry `json:"entries"`
}

func NewCanaryRegistry(dataDir string) *CanaryRegistry {
    return &CanaryRegistry{
        entries:   make(map[string]*CanaryEntry),
        sticky:    make(map[string]*canaryStickyEntry),
        maxSticky: 4096,
        ttl:       24 * time.Hour,
        dataDir:   dataDir,
        nowFn:     time.Now,
    }
}

// newCanaryRegistry builds the engine-owned registry from the boot snapshot:
// data dir comes from store.data_dir (empty = in-memory only) and persisted
// state is restored best-effort.
func newCanaryRegistry(cfg *config.ConfigSnapshot) *CanaryRegistry {
    reg := NewCanaryRegistry(cfg.Config.Store.DataDir)
    reg.Load()
    return reg
}

// Canary exposes the registry for the server-layer admin routes (#836).
// The registry is engine-owned so its state survives config hot-reloads
// (the engine is not rebuilt on reload).
func (e *Engine) Canary() *CanaryRegistry { return e.canary }

// Register adds or replaces the canary for a base model. Share must be in
// (0, 1]; replacing an existing entry clears stale sticky pins that point at
// a different adapter so a re-registration does not strand sessions.
func (c *CanaryRegistry) Register(model, adapter string, share float64, sticky bool) error {
    if model == "" || adapter == "" {
        return errCanaryInvalid("model and adapter are required")
    }
    if share <= 0 || share > 1 {
        return errCanaryInvalid("traffic_share must be in (0, 1]")
    }
    c.mu.Lock()
    defer c.mu.Unlock()
    prev, had := c.entries[model]
    c.entries[model] = &CanaryEntry{
        Model:        model,
        Adapter:      adapter,
        Share:        share,
        Sticky:       sticky,
        RegisteredAt: c.nowFn(),
    }
    if had && prev.Adapter != adapter {
        for k, s := range c.sticky {
            if s.Adapter == prev.Adapter {
                delete(c.sticky, k)
            }
        }
    }
    c.persistLocked()
    slog.Info("canary registered", "model", model, "adapter", adapter, "traffic_share", share, "sticky", sticky)
    return nil
}

// Delete rolls a canary back: removes the entry and every sticky pin.
func (c *CanaryRegistry) Delete(adapter string) bool {
    c.mu.Lock()
    defer c.mu.Unlock()
    removed := false
    for m, e := range c.entries {
        if e.Adapter == adapter {
            delete(c.entries, m)
            removed = true
        }
    }
    for k, s := range c.sticky {
        if s.Adapter == adapter {
            delete(c.sticky, k)
        }
    }
    if removed {
        c.persistLocked()
        slog.Info("canary deleted", "adapter", adapter)
    }
    return removed
}

// Promote pins the canary at 100% traffic for its model (atomic share flip
// — no mixed routing window). Reports whether the (model, adapter) pair
// matched a live entry.
func (c *CanaryRegistry) Promote(model, adapter string) bool {
    c.mu.Lock()
    defer c.mu.Unlock()
    e, ok := c.entries[model]
    if !ok || e.Adapter != adapter {
        return false
    }
    e.Share = 1
    c.persistLocked()
    slog.Info("canary promoted", "model", model, "adapter", adapter)
    return true
}

// List returns a stable copy for the admin readback.
func (c *CanaryRegistry) List() []CanaryEntry {
    c.mu.Lock()
    defer c.mu.Unlock()
    out := make([]CanaryEntry, 0, len(c.entries))
    for _, e := range c.entries {
        out = append(out, *e)
    }
    for i := 0; i < len(out); i++ {
        for j := i + 1; j < len(out); j++ {
            if out[j].Model < out[i].Model {
                out[i], out[j] = out[j], out[i]
            }
        }
    }
    return out
}

// Entry returns a copy of the registered revision for stable-control
// attribution without changing deterministic sampling or sticky state.
func (c *CanaryRegistry) Entry(model string) *CanaryEntry {
    c.mu.Lock()
    defer c.mu.Unlock()
    entry := c.entries[model]
    if entry == nil {
        return nil
    }
    copy := *entry
    return &copy
}

// Apply resolves the canary verdict for a local-backend request. Returns the
// adapter to hot-mount ("none" = no override) and the routing variant
// ("sticky" | "sampled" | "none") for reason strings and metrics. Sticky
// keys already pinned keep their adapter even if the share later drops;
// new keys sample deterministically (sha256(model|key) head) so retries of
// the same key agree without consulting the map.
func (c *CanaryRegistry) Apply(model, stickyKey string) (adapter, variant string) {
    c.mu.Lock()
    defer c.mu.Unlock()
    e, ok := c.entries[model]
    if !ok {
        return "", "none"
    }
    if stickyKey != "" {
        c.sweepStickyLocked()
        if s, exists := c.sticky[stickyKey]; exists {
            if s.Adapter == e.Adapter {
                return e.Adapter, "sticky"
            }
            delete(c.sticky, stickyKey)
        }
    }
    if !canarySample(model, stickyKey, e.Share) {
        return "", "none"
    }
    if e.Sticky && stickyKey != "" {
        if len(c.sticky) >= c.maxSticky {
            c.evictOldestStickyLocked()
        }
        c.sticky[stickyKey] = &canaryStickyEntry{Adapter: e.Adapter, ExpiresAt: c.nowFn().Add(c.ttl)}
    }
    return e.Adapter, "sampled"
}

// canarySample: deterministic share gate — same (model, key) always agrees,
// independent of map state. 1e4 resolution = 0.01% granularity.
func canarySample(model, key string, share float64) bool {
    if share >= 1 {
        return true
    }
    if share <= 0 || key == "" {
        return share >= 1
    }
    h := sha256.Sum256([]byte(model + "|" + key))
    return binary.BigEndian.Uint32(h[:4])%10000 < uint32(share*10000)
}

func (c *CanaryRegistry) sweepStickyLocked() {
    if len(c.sticky) == 0 {
        return
    }
    now := c.nowFn()
    for k, s := range c.sticky {
        if now.After(s.ExpiresAt) {
            delete(c.sticky, k)
        }
    }
}

func (c *CanaryRegistry) evictOldestStickyLocked() {
    var oldestKey string
    var oldest time.Time
    first := true
    for k, s := range c.sticky {
        if first || s.ExpiresAt.Before(oldest) {
            oldestKey, oldest, first = k, s.ExpiresAt, false
        }
    }
    if oldestKey != "" {
        delete(c.sticky, oldestKey)
    }
}

// Persist writes the registry to <data_dir>/canary.json (temp + rename so a
// half-written file is never parsed back). Best-effort: a failed save logs
// and the in-memory state stays authoritative until the next mutation.
func (c *CanaryRegistry) persistLocked() {
    if c.dataDir == "" {
        return
    }
    state := canaryStateFile{Entries: make([]*CanaryEntry, 0, len(c.entries))}
    for _, e := range c.entries {
        state.Entries = append(state.Entries, e)
    }
    blob, err := json.MarshalIndent(state, "", "    ")
    if err != nil {
        slog.Error("canary state marshal failed", "error", err)
        return
    }
    path := filepath.Join(c.dataDir, "canary.json")
    tmp := path + ".tmp"
    if err := os.WriteFile(tmp, blob, 0o600); err != nil {
        slog.Error("canary state write failed", "path", tmp, "error", err)
        return
    }
    if err := os.Rename(tmp, path); err != nil {
        slog.Error("canary state rename failed", "path", path, "error", err)
    }
}

// Load restores the registry from disk at startup. Fail-open: a missing or
// corrupt file starts with an empty registry, never blocks boot.
func (c *CanaryRegistry) Load() {
    if c.dataDir == "" {
        return
    }
    blob, err := os.ReadFile(filepath.Join(c.dataDir, "canary.json"))
    if err != nil {
        if !os.IsNotExist(err) {
            slog.Warn("canary state load failed, starting empty", "error", err)
        }
        return
    }
    var state canaryStateFile
    if err := json.Unmarshal(blob, &state); err != nil {
        slog.Warn("canary state corrupt, starting empty", "error", err)
        return
    }
    c.mu.Lock()
    defer c.mu.Unlock()
    for _, e := range state.Entries {
        if e.Model == "" || e.Adapter == "" || e.Share <= 0 || e.Share > 1 {
            continue
        }
        c.entries[e.Model] = e
    }
    slog.Info("canary state loaded", "entries", len(c.entries))
}

type canaryInvalidError struct{ msg string }

func (e canaryInvalidError) Error() string { return e.msg }

func errCanaryInvalid(msg string) error { return canaryInvalidError{msg: msg} }
