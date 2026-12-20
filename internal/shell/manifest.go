package shell

import (
    "encoding/json"
    "errors"
    "fmt"
    "log/slog"
    "net/url"
    "os"
    "sort"
    "path/filepath"
    "regexp"
    "strings"
    "sync"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/logthrottle"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
)

// Status of a manifest entry as surfaced by the list API. online = a dynamic
// registration with a fresh heartbeat; unreachable = a dynamic registration
// whose heartbeat expired (menu greyed, NOT deleted — PRD §5.2); offline =
// static fallback only (module never registered this process lifetime).
type Status string

const (
    StatusOnline      Status = "online"
    StatusUnreachable Status = "unreachable"
    StatusOffline     Status = "offline"
    // #895: a dynamic registration with a fresh heartbeat and a declared
    // health endpoint but zero completed health probes. Unverified, not
    // dead — the empty -> warming -> healthy ordering makes "registered
    // but never probed" observable instead of masquerading as online.
    StatusWarming Status = "warming"
)

// ManifestView is what GET /api/v1/shell/manifests returns: the manifest
// fields plus the derived liveness status.
type ManifestView struct {
    config.ShellManifest
    Status        Status    `json:"status"`
    LastHeartbeat time.Time `json:"last_heartbeat,omitempty"`
    Registered    bool      `json:"registered"`
    // Unreachable is the host-menu flag (PRD §5.2 greyed-not-removed): any
    // status below online — stale heartbeat (unreachable) or never
    // registered (offline static fallback).
    Unreachable     bool `json:"unreachable"`
    // #895: generation observability (xDS NACK analog) — how many
    // registrations the registry last accepted for this id, and the
    // would-be generation plus validation detail of its last rejection.
    // Zero values omit from the payload.
    LastAcceptedGeneration uint64 `json:"last_accepted_generation,omitempty"`
    LastRejectedGeneration uint64 `json:"last_rejected_generation,omitempty"`
    LastRejectionDetail    string `json:"last_rejection_detail,omitempty"`
    healthGeneration uint64
}

type entry struct {
    manifest      config.ShellManifest
    lastHeartbeat time.Time
    dynamic       bool
    // K1 (#261) gateway-issued service key state. The key ID and SHA-256
    // hashes live on the entry — never on the manifest — so no manifest
    // JSON (registration response included) can carry them. The plaintext
    // credential rides manifest.APIKey: that is the existing proxy
    // injection path, the existing List() zeroing target, and the existing
    // persistence channel, so a gateway-issued key inherits all three
    // invariants without a parallel secret store.
    serviceKeyID        string
    serviceKeyHash      string // sha256 hex of the current fm- key; "" = none issued
    serviceKeyPrevHash  string // sha256 hex of the pre-rotation key (dual-active grace)
    serviceKeyRotatedAt time.Time
    serviceKeyRevoked   bool
    // #468: last successful service-key authentication (the module itself
    // presented its fm- key, e.g. heartbeat auth). Zero = the module never
    // consumed the key — the proxy injects the credential for such modules,
    // so rotating on their admin-plane re-registers would churn keys nobody
    // can use. Persisted so a restart does not unlock rotation retroactively.
    serviceKeyAuthAt time.Time
}

// persistedManifest is the on-disk shape of a dynamic registration
// (store.data_dir/shell_manifests.json, #230). Only dynamic registrations
// persist — static fallback entries live in config.yaml by definition.
type persistedManifest struct {
    config.ShellManifest
    LastHeartbeat        time.Time `json:"last_heartbeat"`
    ServiceKeyID         string    `json:"service_key_id,omitempty"`
    ServiceKeyHash       string    `json:"service_key_hash,omitempty"`
    ServiceKeyPrevHash   string    `json:"service_key_prev_hash,omitempty"`
    ServiceKeyRotatedAt  time.Time `json:"service_key_rotated_at,omitempty"`
    ServiceKeyRevoked    bool      `json:"service_key_revoked,omitempty"`
    ServiceKeyAuthAt     time.Time `json:"service_key_auth_at,omitempty"`
}

// Registry holds dynamic registrations plus the static fallback list.
// Idempotent upsert by id (PRD §5.2): a re-registration overwrites the
// manifest fields and resets the heartbeat, never duplicates.
type Registry struct {
    mu              sync.RWMutex
    // saveMu guards the temp-file-plus-rename write in save() and the
    // Load() read. It is separate from mu: the write happens outside the
    // state lock (slow I/O must not block reads), but two writers still
    // cannot share one temp path.
    saveMu          sync.Mutex
    // lastPersisted records the manifest ids present in the store file as of
    // this process's last Load or save (#542). A disk id that is neither in
    // memory nor here was written by another gateway process sharing the
    // same data_dir and is adopted instead of clobbered on the next save.
    lastPersisted   map[string]bool
    dynamic         map[string]*entry
    staticFallback  []config.ShellManifest
    heartbeatExpiry time.Duration
    allowlist       []string
    // lastHealthy records the most recent successful health probe per
    // manifest id (health.go poller). A static fallback entry with a fresh
    // probe is surfaced online even though no dynamic registration exists.
    lastHealthy map[string]time.Time
    lastUnhealthy map[string]time.Time
    lastHealthOK map[string]bool
    healthVerificationRequired map[string]bool
    healthGeneration map[string]uint64
    // builtins are gateway-owned manifest ids (the auto-registered
    // fusion-admin, #216). They are dynamic registrations in every other
    // respect, but NOT API-owned: Remove rejects them like static entries
    // (#253) — a restart re-registers them, yet the process-lifetime menu
    // loss is a config-plane change, not an API one.
    builtins map[string]struct{}
    // #895: per-manifest generation observability (xDS NACK analog).
    // lastAcceptedGen counts accepted upserts per id; a rejected upsert
    // records the would-be generation and the validation detail so the
    // submitter can observe what the registry last accepted and why it
    // last said no. One atomic write under mu in Upsert/recordRejection.
    lastAcceptedGen     map[string]uint64
    lastRejectedGen     map[string]uint64
    lastRejectionDetail map[string]string
    // proxyUpstreams mirrors web_shell.modules[*].upstream (the static
    // proxy mapping the server feeds in at setup). Read-only drift
    // reference: when a module self-registers an upstream that disagrees
    // with the static entry, the proxy silently dials the static one
    // (#478 - both ports health 200, nothing else surfaces the mismatch),
    // so Upsert WARNs on the disagreement.
    proxyUpstreams map[string]string
    // path is the persistence file for dynamic registrations ("" = memory
    // only). When set, Upsert persists and Load restores on boot (#230);
    // the loaded lastHeartbeat is kept as-is, so a stale entry comes back
    // unreachable and the heartbeat/health-poll offline marking still
    // applies — a restart never resurrects a dead module to online.
    path string
}

func NewRegistry(staticFallback []config.ShellManifest, allowlist []string, heartbeatExpiry time.Duration) *Registry {
    if heartbeatExpiry <= 0 {
        heartbeatExpiry = 30 * time.Second
    }
    return &Registry{
        dynamic:         make(map[string]*entry),
        lastPersisted:   make(map[string]bool),
        staticFallback:  staticFallback,
        heartbeatExpiry: heartbeatExpiry,
        allowlist:       allowlist,
        lastHealthy:     make(map[string]time.Time),
        lastUnhealthy:   make(map[string]time.Time),
        lastHealthOK:    make(map[string]bool),
        healthVerificationRequired: make(map[string]bool),
        healthGeneration: make(map[string]uint64),
        lastAcceptedGen:     make(map[string]uint64),
        lastRejectedGen:     make(map[string]uint64),
        lastRejectionDetail: make(map[string]string),
        builtins:        make(map[string]struct{}),
        proxyUpstreams:  make(map[string]string),
    }
}

// SetProxyUpstreams feeds the static web_shell.modules upstream map into the
// registry for #478 drift detection. Called once at server setup; safe to
// call again on config reload - the map is replaced wholesale.
func (r *Registry) SetProxyUpstreams(m map[string]string) {
    r.mu.Lock()
    defer r.mu.Unlock()
    r.proxyUpstreams = make(map[string]string, len(m))
    for id, up := range m {
        r.proxyUpstreams[id] = up
    }
}

// Upsert registers or refreshes a manifest. Validation: required fields, id
// shape (fusion-*), device/category vocabulary, and the entry origin
// whitelist (A7 — reject 403 at registration, not at load time).
// #895: every outcome is observable — an accepted upsert bumps the per-id
// accepted generation, a rejected one records the would-be generation and
// the validation detail (xDS NACK analog).
func (r *Registry) Upsert(m config.ShellManifest) error {
    if err := validateManifest(m); err != nil {
        r.recordRejection(m.ID, err)
        return err
    }
    if !strings.HasPrefix(m.ID, "fusion-") {
        err := fmt.Errorf("manifest id %q must use the fusion-<name> prefix", m.ID)
        r.recordRejection(m.ID, err)
        return err
    }
    if err := r.checkEntryAllowlist(m.Entry); err != nil {
        r.recordRejection(m.ID, err)
        return err
    }
    if err := validateUpstreamURL(m); err != nil {
        r.recordRejection(m.ID, err)
        return err
    }

    r.mu.Lock()
    prev, exists := r.dynamic[m.ID]
    e := &entry{
        manifest:      m,
        lastHeartbeat: time.Now(),
        dynamic:       true,
    }
    if exists && m.APIKey == "" {
        // #261 K1: re-registration without api_key keeps the gateway-issued
        // service key (and its rotation/revocation state) — a module
        // heartbeating with its fm- key must not be locked out by its own
        // idempotent re-registration. A body that carries api_key reverts
        // to the module-supplied credential path and drops the issued key.
        // #277: the plaintext itself must survive too — it rides
        // manifest.APIKey (the proxy injection path), and dropping it here
        // wiped the credential in memory AND in the persisted store while
        // the retained hash kept the heartbeat green: module reachable,
        // proxy broken, plaintext unrecoverable without an admin rotate.
        e.manifest.APIKey = prev.manifest.APIKey
        e.serviceKeyID = prev.serviceKeyID
        e.serviceKeyHash = prev.serviceKeyHash
        e.serviceKeyPrevHash = prev.serviceKeyPrevHash
        e.serviceKeyRotatedAt = prev.serviceKeyRotatedAt
        e.serviceKeyRevoked = prev.serviceKeyRevoked
        e.serviceKeyAuthAt = prev.serviceKeyAuthAt
    }
    r.dynamic[m.ID] = e
    r.lastAcceptedGen[m.ID]++
    if exists && probeIdentityChanged(prev.manifest, e.manifest) {
        r.invalidateHealthLocked(m.ID)
    }
    r.warnUpstreamDriftLocked(m)
    r.warnGroupTitleMismatchLocked(m)
    if exists {
        // #468: keep-alive re-registrations arrive every ~15s per source —
        // throttle to 1 per 5m per id, the suppressed count carries the volume.
        if allowed, suppressed := reRegisterLog.AllowWithSuppressed(m.ID); allowed {
            slog.Info("shell manifest re-registered (idempotent upsert)", "id", m.ID, "entry", m.Entry, "suppressed", suppressed)
        }
    } else {
        slog.Info("shell manifest registered", "id", m.ID, "entry", m.Entry, "category", m.Category)
    }
    r.mu.Unlock()
    // Persist the dynamic registration after releasing the lock (#230).
    // A failed write must not fail the registration itself — log loudly;
    // the next upsert retries the write.
    if err := r.save(); err != nil {
        slog.Error("shell manifest registry save failed", "path", r.path, "error", err)
    }
    return nil
}

// recordRejection stores the would-be generation and validation detail for
// a rejected registration (#895). Unattributable payloads (empty id) are
// skipped — there is no manifest to attach the observation to. The log is
// throttled: modules retry on their heartbeat cadence, an unthrottled WARN
// would flood the log the way the #281 sweep cleaned up.
func (r *Registry) recordRejection(id string, err error) {
    if id == "" {
        return
    }
    r.mu.Lock()
    r.lastRejectedGen[id] = r.lastAcceptedGen[id] + 1
    r.lastRejectionDetail[id] = err.Error()
    r.mu.Unlock()
    if rejectWarn.Allow(id) {
        slog.Warn("shell manifest registration rejected", "id", id, "error", err)
    }
}

// groupTitleWarn throttles group-title mismatch warnings (#297): sibling
// modules re-register on every heartbeat (15s), an unthrottled WARN would
// flood the log the way the #281 log-flood sweep cleaned up.
var groupTitleWarn = logthrottle.New(5 * time.Minute)

// rejectWarn throttles #895 registration-rejection warnings: rejected
// payloads re-arrive on the module heartbeat cadence, same flood risk the
// other registry throttles guard against.
var rejectWarn = logthrottle.New(5 * time.Minute)

// categoryWarn throttles legacy-category normalization warnings (#463): one
// per (module, raw value) per window — the end state is every module
// self-reporting correctly and the map below becoming a no-op.
var categoryWarn = logthrottle.New(5 * time.Minute)

// normalizeCategory maps legacy/pre-taxonomy category values onto the
// four-group aggregation enum (#463): the API only ever emits
// core/governance/domain/platform. dev (legacy experiments) folds into
// core, infra into platform, and anything unrecognized/empty into the
// platform safe default for infrastructure-ish modules. View-level only —
// stored registrations keep their raw values.
func normalizeCategory(id, raw string) string {
    switch raw {
    case "core", "governance", "domain", "platform":
        return raw
    case "dev":
        if categoryWarn.Allow(id + ":dev") {
            slog.Warn("shell manifest category normalized (legacy value, fix the source self-report)",
                "id", id, "raw", raw, "normalized", "core")
        }
        return "core"
    case "infra":
        if categoryWarn.Allow(id + ":infra") {
            slog.Warn("shell manifest category normalized (legacy value, fix the source self-report)",
                "id", id, "raw", raw, "normalized", "platform")
        }
        return "platform"
    default:
        if categoryWarn.Allow(id + ":" + raw) {
            slog.Warn("shell manifest category normalized (unrecognized value, fix the source self-report)",
                "id", id, "raw", raw, "normalized", "platform")
        }
        return "platform"
    }
}

// reRegisterLog throttles idempotent re-registration INFOs (#468): keep-alive
// modules re-register every ~15s, the first line per 5m per id plus a
// suppressed count carries the full volume.
var reRegisterLog = logthrottle.New(5 * time.Minute)

// upstreamDriftWarn throttles #478 upstream-drift warnings: heartbeating
// modules re-register every ~15s, one WARN per 5m per id plus a suppressed
// count carries the volume.
var upstreamDriftWarn = logthrottle.New(5 * time.Minute)

// warnUpstreamDriftLocked surfaces the #478 drift class: the static
// web_shell.modules entry and the module's own registration disagree on the
// proxy upstream. The proxy always dials the static one, so a stale static
// port silently mis-routes the iframe document (plugins-ecosystem: static
// :8765 API server hangs on "/", webui :8795 was never consulted; both
// healths 200 so nothing else caught it). Warning, never rejecting - the
// static override is a documented feature (#232/#256); the WARN is for
// operators who did not intend the override. Caller must hold r.mu (write).
func (r *Registry) warnUpstreamDriftLocked(m config.ShellManifest) {
    if m.Upstream == "" {
        return
    }
    stat, ok := r.proxyUpstreams[m.ID]
    if !ok || stat == "" {
        return
    }
    if strings.TrimRight(stat, "/") == strings.TrimRight(m.Upstream, "/") {
        return
    }
    if allowed, suppressed := upstreamDriftWarn.AllowWithSuppressed(m.ID); allowed {
        slog.Warn("shell module upstream drift: static config vs self-registered upstream differ; proxy dials the static entry",
            "id", m.ID, "static_upstream", stat, "registered_upstream", m.Upstream, "suppressed", suppressed)
    }
}

// warnGroupTitleMismatchLocked enforces the group-title agreement contract
// (#297): siblings sharing a group id must agree on the display title —
// first registered wins, a mismatch is a warning, never a rejection (the
// field is display-only). Caller must hold r.mu (write).
func (r *Registry) warnGroupTitleMismatchLocked(m config.ShellManifest) {
    if m.Group == "" || m.GroupTitle == "" {
        return
    }
    check := func(other config.ShellManifest) {
        if other.ID == m.ID || other.Group != m.Group {
            return
        }
        if other.GroupTitle != "" && other.GroupTitle != m.GroupTitle && groupTitleWarn.Allow(m.Group) {
            slog.Warn("shell manifest group_title mismatch: first registered wins",
                "group", m.Group, "id", m.ID, "group_title", m.GroupTitle,
                "conflicting_id", other.ID, "registered_group_title", other.GroupTitle)
        }
    }
    for _, other := range r.dynamic {
        check(other.manifest)
    }
    for _, other := range r.staticFallback {
        check(other)
    }
}

// SetPersistence points the registry at a store file (must be called before
// Load). Empty path keeps the registry memory-only.
func (r *Registry) SetPersistence(path string) {
    r.mu.Lock()
    defer r.mu.Unlock()
    r.path = path
}

// Load restores dynamic registrations from the store file (#230). A missing
// file is not an error (fresh install). Each entry is re-validated against
// the CURRENT manifest rules and entry allowlist — a stale store entry that
// no longer validates (config allowlist tightened, bad shape) is skipped
// with a warning, never fatal. Load must be called before any Upsert.
func (r *Registry) Load() error {
    r.mu.RLock()
    path := r.path
    r.mu.RUnlock()
    if path == "" {
        return nil
    }
    // The file lock serialises the read against another gateway process's
    // save() on a shared data_dir (#542): without it a concurrent rename can
    // leave this read with a torn or just-replaced file.
    r.saveMu.Lock()
    defer r.saveMu.Unlock()
    lockFile, lockErr := lockStore(path)
    if lockErr != nil {
        slog.Warn("shell manifest store lock unavailable, loading unlocked", "path", path, "error", lockErr)
    } else {
        defer releaseStore(lockFile)
    }
    raw, err := os.ReadFile(path)
    if os.IsNotExist(err) {
        return nil
    }
    if err != nil {
        return fmt.Errorf("read shell manifest store: %w", err)
    }
    var persisted []persistedManifest
    if err := json.Unmarshal(raw, &persisted); err != nil {
        return fmt.Errorf("parse shell manifest store %s: %w", path, err)
    }
    r.mu.Lock()
    for i := range persisted {
        p := persisted[i]
        m := p.ShellManifest
        if err := r.validateForStoreLocked(m); err != nil {
            slog.Warn("shell manifest store entry skipped (no longer valid)", "id", m.ID, "error", err)
            continue
        }
        r.dynamic[m.ID] = &entry{
            manifest:            m,
            lastHeartbeat:       p.LastHeartbeat,
            dynamic:             true,
            serviceKeyID:        p.ServiceKeyID,
            serviceKeyHash:      p.ServiceKeyHash,
            serviceKeyPrevHash:  p.ServiceKeyPrevHash,
            serviceKeyRotatedAt: p.ServiceKeyRotatedAt,
            serviceKeyRevoked:   p.ServiceKeyRevoked,
            serviceKeyAuthAt:    p.ServiceKeyAuthAt,
        }
    }
    n := len(r.dynamic)
    r.lastPersisted = make(map[string]bool, n)
    for id := range r.dynamic {
        r.lastPersisted[id] = true
    }
    r.mu.Unlock()
    slog.Info("shell manifest store loaded", "path", path, "manifests", n)
    return nil
}

// validateForStoreLocked applies the same gates as Upsert. Called with r.mu
// held (Lock or RLock) — it reads allowlist only.
func (r *Registry) validateForStoreLocked(m config.ShellManifest) error {
    if err := validateManifest(m); err != nil {
        return err
    }
    if !strings.HasPrefix(m.ID, "fusion-") {
        return fmt.Errorf("manifest id %q must use the fusion-<name> prefix", m.ID)
    }
    if err := validateUpstreamURL(m); err != nil {
        return err
    }
    return r.checkEntryAllowlist(m.Entry)
}

// save snapshots the dynamic registrations and writes them atomically
// (temp file + rename, 0600). Heartbeat-only refreshes are NOT persisted —
// a restart drops at most the last heartbeat interval of liveness, and the
// next keepalive re-marks the module online.
func (r *Registry) save() error {
    // saveMu serialises concurrent save() calls. They share one temp path
    // (path + ".tmp"), so two interleaved writers made whichever rename lost
    // the race fail with "no such file or directory" — the winner had already
    // moved the temp file away. Serialising also keeps each rename ordered
    // after its own snapshot, so the newest state is the one left on disk.
    r.saveMu.Lock()
    defer r.saveMu.Unlock()
    r.mu.RLock()
    path := r.path
    if path == "" {
        r.mu.RUnlock()
        return nil
    }
    r.mu.RUnlock()
    // Cross-process guard (#542): with two gateway instances on one data_dir
    // each process's full rewrite used to drop the other's registrations.
    // The flock serialises read-modify-write cycles; adoptForeign merges
    // registrations written by the other process since our last Load/save.
    lockFile, lockErr := lockStore(path)
    if lockErr != nil {
        slog.Warn("shell manifest store lock unavailable, saving unlocked", "path", path, "error", lockErr)
    } else {
        defer releaseStore(lockFile)
        r.adoptForeign(path)
    }
    r.mu.RLock()
    persisted := make([]persistedManifest, 0, len(r.dynamic))
    for _, e := range r.dynamic {
        persisted = append(persisted, persistedManifest{
            ShellManifest:       e.manifest,
            LastHeartbeat:       e.lastHeartbeat,
            ServiceKeyID:        e.serviceKeyID,
            ServiceKeyHash:      e.serviceKeyHash,
            ServiceKeyPrevHash:  e.serviceKeyPrevHash,
            ServiceKeyRotatedAt: e.serviceKeyRotatedAt,
            ServiceKeyRevoked:   e.serviceKeyRevoked,
            ServiceKeyAuthAt:    e.serviceKeyAuthAt,
        })
    }
    r.mu.RUnlock()
    if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
        return fmt.Errorf("create shell manifest store dir: %w", err)
    }
    raw, err := json.MarshalIndent(persisted, "", "    ")
    if err != nil {
        return fmt.Errorf("marshal shell manifests: %w", err)
    }
    // #776: pid-suffixed temp name — during a blue-green handover overlap two
    // gateway processes share the data_dir; a shared ".tmp" path made the
    // losing rename fail with ENOENT (the #401 class). Pid suffix removes the
    // collision; the store flock above still serializes the read-modify-write.
    tmp := fmt.Sprintf("%s.%d.tmp", path, os.Getpid())
    if err := os.WriteFile(tmp, raw, 0o600); err != nil {
        return fmt.Errorf("write shell manifest temp: %w", err)
    }
    if err := os.Rename(tmp, path); err != nil {
        return fmt.Errorf("rename shell manifest store: %w", err)
    }
    r.mu.Lock()
    r.lastPersisted = make(map[string]bool, len(persisted))
    for _, p := range persisted {
        r.lastPersisted[p.ShellManifest.ID] = true
    }
    r.mu.Unlock()
    return nil
}


// adoptForeign merges registrations another gateway process wrote to the
// store file since our last Load or save (#542). An id counts as foreign
// only when it is on disk but neither in memory nor in lastPersisted:
// lastPersisted records what this process last read or wrote, so entries
// this process deleted stay deleted, and concurrent updates to entries we
// already hold keep our in-memory state (the next write is ours). Called
// with saveMu held and, when the lock was acquired, the file lock held.
// Without tombstones there is one residual race: if process A removes an
// entry that process B still holds in memory, B's next save re-adds it. The
// production failure this fixes — whole manifests vanishing because another
// instance's snapshot predated them — is gone either way.
func (r *Registry) adoptForeign(path string) {
    raw, err := os.ReadFile(path)
    if os.IsNotExist(err) {
        return
    }
    if err != nil {
        slog.Warn("shell manifest store unreadable before save, overwriting", "path", path, "error", err)
        return
    }
    var disk []persistedManifest
    if err := json.Unmarshal(raw, &disk); err != nil {
        slog.Warn("shell manifest store unparsable before save, overwriting", "path", path, "error", err)
        return
    }
    r.mu.Lock()
    defer r.mu.Unlock()
    adopted := 0
    for i := range disk {
        p := disk[i]
        m := p.ShellManifest
        if _, ok := r.dynamic[m.ID]; ok || r.lastPersisted[m.ID] {
            continue
        }
        if err := r.validateForStoreLocked(m); err != nil {
            slog.Warn("foreign shell manifest store entry skipped", "id", m.ID, "error", err)
            continue
        }
        r.dynamic[m.ID] = &entry{
            manifest:            m,
            lastHeartbeat:       p.LastHeartbeat,
            dynamic:             true,
            serviceKeyID:        p.ServiceKeyID,
            serviceKeyHash:      p.ServiceKeyHash,
            serviceKeyPrevHash:  p.ServiceKeyPrevHash,
            serviceKeyRotatedAt: p.ServiceKeyRotatedAt,
            serviceKeyRevoked:   p.ServiceKeyRevoked,
            serviceKeyAuthAt:    p.ServiceKeyAuthAt,
        }
        adopted++
    }
    if adopted > 0 {
        slog.Info("adopted shell manifests written by another gateway process", "count", adopted, "path", path)
    }
}

// Heartbeat refreshes the liveness clock of one dynamic manifest.
// Liveness ONLY: an empty heartbeat body never touches the stored manifest
// fields. Ext-field drift (pages/searchProviders/notifications/home) is
// converged by HeartbeatWithManifest when the heartbeat carries the module's
// current manifest (#284) — that is the documented refresh semantic.
func (r *Registry) Heartbeat(id string) error {
    r.mu.Lock()
    defer r.mu.Unlock()
    e, ok := r.dynamic[id]
    if !ok {
        return fmt.Errorf("manifest %q not registered", id)
    }
    e.lastHeartbeat = time.Now()
    return nil
}

// HeartbeatWithManifest refreshes the liveness clock AND converges the stored
// manifest fields when the heartbeat body carries the module's current
// manifest (#284). A module that only ever heartbeats (no restart, no
// re-registration) previously kept the stale pages/searchProviders/
// notifications/home forever; with this, a heartbeat carrying the full
// manifest atomically overwrites the stored entry — same validation gates as
// Upsert, same service-key retention (#261/#277: an empty api_key keeps the
// gateway-issued fm- key material AND plaintext; a supplied api_key reverts
// to the module-supplied path), and the change persists (unlike a plain
// heartbeat, which is deliberately never persisted). m == nil falls back to
// a plain Heartbeat. The id mismatch error and validation errors are
// returned to the handler; the caller decides whether liveness still counts.
func (r *Registry) HeartbeatWithManifest(id string, m *config.ShellManifest) error {
    if m == nil {
        return r.Heartbeat(id)
    }
    if m.ID != id {
        return fmt.Errorf("manifest body id %q does not match heartbeat path id %q", m.ID, id)
    }
    if err := validateManifest(*m); err != nil {
        return err
    }
    if !strings.HasPrefix(m.ID, "fusion-") {
        return fmt.Errorf("manifest id %q must use the fusion-<name> prefix", m.ID)
    }
    if err := r.checkEntryAllowlist(m.Entry); err != nil {
        return err
    }
    if err := validateUpstreamURL(*m); err != nil {
        return err
    }

    r.mu.Lock()
    e, ok := r.dynamic[id]
    if !ok {
        r.mu.Unlock()
        return fmt.Errorf("manifest %q not registered", id)
    }
    // The entry is mutated in place, so the service-key state (hashes,
    // rotation/revocation flags) on the entry survives untouched — only the
    // manifest fields swap. An empty api_key keeps the retained upstream
    // credential plaintext (#277); a supplied one reverts to the
    // module-supplied path and drops the issued key (same rule as Upsert).
    fresh := *m
    if fresh.APIKey == "" {
        fresh.APIKey = e.manifest.APIKey
    }
    if probeIdentityChanged(e.manifest, fresh) {
        r.invalidateHealthLocked(id)
    }
    e.manifest = fresh
    e.lastHeartbeat = time.Now()
    r.mu.Unlock()
    // The manifest fields changed — persist, unlike a plain heartbeat
    // (liveness-only refreshes are intentionally not persisted).
    if err := r.save(); err != nil {
        slog.Error("shell manifest registry save failed", "path", r.path, "error", err)
    }
    slog.Info("shell manifest refreshed via heartbeat", "id", id, "entry", m.Entry)
    return nil
}

// Sentinel errors surfaced by Remove, mapped to HTTP statuses by the delete
// handler (#253): unknown id → 404, config-owned static manifest → 409.
var (
    ErrManifestNotFound = errors.New("shell manifest not registered")
    ErrManifestStatic   = errors.New("static manifest is config-owned and cannot be deleted via the API")
    // ErrEntryOriginNotAllowed marks the A7 policy rejection: the manifest
    // entry origin is outside shell.entry_origin_allowlist. The upsert
    // handler maps it to 403 (policy denial), while schema-validation
    // failures map to 400 (#601).
    ErrEntryOriginNotAllowed = errors.New("manifest entry origin not in shell.entry_origin_allowlist")
)

// Remove drops a dynamic registration and persists the store file (#253) —
// the API-level counterpart of Upsert, so test registrations can be cleaned
// up without editing shell_manifests.json by hand. Static fallback entries
// (cfg.Shell.Manifests) are NOT API-owned: they would keep rendering offline
// from config even after a dynamic delete, so removing them is rejected
// (409) rather than silently returning 200 for an entry that survives.
// Removing an unknown id is a 404 condition (not idempotent-200): the shell
// host should distinguish "already gone" from "deleted now".
// MarkBuiltin records a gateway-owned manifest id (auto-registered at
// startup). Builtins are protected from API deletion like static entries.
func (r *Registry) MarkBuiltin(id string) {
    r.mu.Lock()
    r.builtins[id] = struct{}{}
    r.mu.Unlock()
}

func (r *Registry) Remove(id string) error {
    r.mu.Lock()
    if _, isBuiltin := r.builtins[id]; isBuiltin {
        r.mu.Unlock()
        return ErrManifestStatic
    }
    _, isDynamic := r.dynamic[id]
    if !isDynamic {
        for _, m := range r.staticFallback {
            if m.ID == id {
                r.mu.Unlock()
                return ErrManifestStatic
            }
        }
        r.mu.Unlock()
        return ErrManifestNotFound
    }
    delete(r.dynamic, id)
    r.deleteHealthLocked(id)
    r.healthGeneration[id]++
    r.mu.Unlock()
    // Persist after releasing the lock (same pattern as Upsert): a failed
    // write must not fail the delete — log loudly, the next mutation retries.
    if err := r.save(); err != nil {
        slog.Error("shell manifest registry save failed", "path", r.path, "error", err)
    }
    slog.Info("shell manifest removed", "id", id)
    return nil
}

// ReplaceStatic swaps the static fallback list (#453): config hot-reload
// rebuilt the snapshot but the registry kept its construction-time static
// entries, so a module added to web_shell.manifests stayed invisible in the
// sidebar until a process restart. Health observations survive for ids that
// remain listed; observations for removed ids are pruned so a later re-add
// starts offline instead of resurrecting a stale "online".
func (r *Registry) ReplaceStatic(manifests []config.ShellManifest) {
    r.mu.Lock()
    defer r.mu.Unlock()
    previous := r.staticFallback
    r.staticFallback = manifests
    previousByID := make(map[string]config.ShellManifest, len(previous))
    for _, m := range previous {
        previousByID[m.ID] = m
    }
    keep := make(map[string]config.ShellManifest, len(manifests))
    for _, m := range manifests {
        keep[m.ID] = m
    }
    for _, previousManifest := range previous {
        current, retained := keep[previousManifest.ID]
        if !retained || probeIdentityChanged(previousManifest, current) {
            r.invalidateHealthLocked(previousManifest.ID)
        }
    }
    for id, current := range keep {
        _, existed := previousByID[id]
        if existed || current.Health == "" {
            continue
        }
        if dynamic, ok := r.dynamic[id]; ok && dynamic.manifest.Health != current.Health {
            r.invalidateHealthLocked(id)
        }
    }
    slog.Info("shell static manifests replaced", "count", len(manifests))
}

func (r *Registry) HeartbeatExpired(id string, now time.Time) bool {
    r.mu.RLock()
    defer r.mu.RUnlock()
    e, ok := r.dynamic[id]
    return ok && now.Sub(e.lastHeartbeat) > r.heartbeatExpiry
}

func (r *Registry) removeIfExpired(id string) (bool, error) {
    r.mu.Lock()
    defer r.mu.Unlock()
    e, ok := r.dynamic[id]
    if !ok {
        return false, ErrManifestNotFound
    }
    if _, isBuiltin := r.builtins[id]; isBuiltin {
        return false, ErrManifestStatic
    }
    if time.Since(e.lastHeartbeat) <= r.heartbeatExpiry {
        return false, nil
    }
    r.deleteLocked(id)
    r.healthGeneration[id]++
    return true, nil
}

func (r *Registry) deleteLocked(id string) {
    delete(r.dynamic, id)
    r.deleteHealthLocked(id)
}

func (r *Registry) deleteHealthLocked(id string) {
    delete(r.lastHealthy, id)
    delete(r.lastUnhealthy, id)
    delete(r.lastHealthOK, id)
}

func (r *Registry) invalidateHealthLocked(id string) {
    r.deleteHealthLocked(id)
    r.healthVerificationRequired[id] = true
    r.healthGeneration[id]++
}

func probeIdentityChanged(previous, current config.ShellManifest) bool {
    return previous.Health != current.Health || previous.Upstream != current.Upstream || previous.APIKey != current.APIKey
}

// probeableHealthDeclared reports whether the manifest health field names an
// endpoint the poller can actually probe: an absolute http(s) URL or a
// /shell/<id>/-form same-origin path. A bare relative path ("/healthz") is
// only resolvable when a base origin is configured; the warming status must
// not latch onto endpoints no probe will ever complete for (#895).
func probeableHealthDeclared(health string) bool {
    return strings.HasPrefix(health, "http://") ||
        strings.HasPrefix(health, "https://") ||
        strings.HasPrefix(health, "/shell/")
}

// List returns static fallback entries plus dynamic registrations, each with
// its derived status. Static entries whose id has a dynamic registration are
// suppressed (the dynamic one wins). Stale dynamic entries stay listed as
// unreachable — never deleted. APIKey is always zeroed (#232): the list is
// session-visible, and the upstream credential must never reach the client.
func (r *Registry) List() []ManifestView {
    now := time.Now()
    r.mu.RLock()
    defer r.mu.RUnlock()

    views := make([]ManifestView, 0, len(r.dynamic)+len(r.staticFallback))
    for _, e := range r.dynamic {
        status := statusOf(e, now, r.heartbeatExpiry)
        if healthy, observed := r.lastHealthOK[e.manifest.ID]; observed && !healthy {
            status = StatusUnreachable
        }
        m := e.manifest
        // #455: taxonomy (category/sort) is a deployment-side decision —
        // the static web_shell.manifests entry is the authority for ids it
        // lists, so a module heartbeat re-registration cannot flip the
        // operator's classification or sink the entry to the sidebar bottom
        // by re-registering without a sort.
        for _, s := range r.staticFallback {
            if s.ID == m.ID {
                m.Category = s.Category
                m.Sort = s.Sort
                m.Entry = s.Entry
                m.Health = s.Health
                break
            }
        }
        if probeableHealthDeclared(m.Health) && r.healthVerificationRequired[m.ID] {
            status = StatusUnreachable
        }
        // #895: registered + heartbeat-current + a probeable declared
        // health endpoint + zero completed health probes = warming. A
        // completed-but-failed probe stays unreachable (fresh failure
        // visible, #885); a bare-relative health path the poller cannot
        // resolve (no base origin) keeps the pre-warming online behavior
        // because no probe will ever complete for it.
        if status == StatusOnline && probeableHealthDeclared(m.Health) {
            if _, observed := r.lastHealthOK[m.ID]; !observed {
                status = StatusWarming
            }
        }
        m.APIKey = ""
        m.Category = normalizeCategory(m.ID, m.Category)
        views = append(views, ManifestView{
            ShellManifest: m,
            Status:        status,
            LastHeartbeat: e.lastHeartbeat,
            Registered:    true,
            Unreachable:   status == StatusUnreachable || status == StatusOffline,
            LastAcceptedGeneration: r.lastAcceptedGen[m.ID],
            LastRejectedGeneration: r.lastRejectedGen[m.ID],
            LastRejectionDetail:    r.lastRejectionDetail[m.ID],
            healthGeneration: r.healthGeneration[m.ID],
        })
    }
    for _, m := range r.staticFallback {
        if _, live := r.dynamic[m.ID]; live {
            continue
        }
        status := StatusOffline
        healthyAt, wasHealthy := r.lastHealthy[m.ID]
        freshSuccess := wasHealthy && now.Sub(healthyAt) <= r.heartbeatExpiry
        if healthy, observed := r.lastHealthOK[m.ID]; observed && !healthy && freshSuccess {
            status = StatusUnreachable
        } else if freshSuccess {
            status = StatusOnline
        }
        m.APIKey = ""
        m.Category = normalizeCategory(m.ID, m.Category)
        views = append(views, ManifestView{
            ShellManifest: m,
            Status:        status,
            Registered:    false,
            Unreachable:   status != StatusOnline,
            healthGeneration: r.healthGeneration[m.ID],
        })
    }
    // #455 MT-2: deterministic sidebar order — explicit `sort` wins
    // (convention: core 1x / governance 2x / domain 3x / platform 4x),
    // unsorted entries (sort=0) sink below sorted ones, ties break by id.
    sort.SliceStable(views, func(i, j int) bool {
        si, sj := effectiveSort(views[i].ShellManifest), effectiveSort(views[j].ShellManifest)
        if si != sj {
            return si < sj
        }
        return views[i].ID < views[j].ID
    })
    return views
}

// effectiveSort maps sort=0 (unset) past every explicit value so modules
// that declare a sort always precede ones that do not.
func effectiveSort(m config.ShellManifest) int {
    if m.Sort <= 0 {
        return 1 << 30
    }
    return m.Sort
}

// UpstreamFor resolves the /shell/<id>/ proxy target from a dynamic
// registration's own routing fields (#232). ok=false when the manifest did
// not carry an upstream (static-config-only module). Secrets stay inside the
// gateway — only the proxy consumes this.
func (r *Registry) UpstreamFor(id string) (string, string, bool) {
    r.mu.RLock()
    defer r.mu.RUnlock()
    e, ok := r.dynamic[id]
    if !ok || e.manifest.Upstream == "" {
        return "", "", false
    }
    return e.manifest.Upstream, e.manifest.APIKey, true
}

// CredentialFor returns the dynamic registration's current upstream
// credential (#294) — the module-supplied api_key or the gateway-issued fm-
// key (EnsureServiceKey/RotateServiceKey keep manifest.APIKey in sync with
// what the module validates). ok=false when no dynamic registration exists;
// the caller falls back to the static web_shell.modules[].api_key, which can
// go stale across rotations.
func (r *Registry) CredentialFor(id string) (string, bool) {
    r.mu.RLock()
    defer r.mu.RUnlock()
    e, ok := r.dynamic[id]
    if !ok {
        return "", false
    }
    return e.manifest.APIKey, true
}

// convergeCredentialWarn throttles the #669 convergence INFO (1 per 5m per
// module): divergence is a persistent condition until the upstream stores
// the gateway-issued key or sends api_key in its registration body, so an
// unthrottled log would flood on every proxy 401.
var convergeCredentialWarn = logthrottle.New(5 * time.Minute)

// ConvergeCredential adopts newKey as the module's proxy credential (#669)
// when — and only when — failedKey is still the authoritative dynamic
// credential. The proxy calls this after the upstream rejected the injected
// dynamic credential with 401: the "dynamic wins" preference (#294) is only
// an assumption that the module holds the gateway-issued key, and a 401 is
// the one hard signal that the assumption broke (module regenerated its own
// store across a restart and never consumed the issued plaintext). Failing
// closed on every guard: no dynamic entry, not the failed credential, or
// newKey equal to it — no swap, no state churn. The static api_key never
// converges back to dynamic, so a wrong guess cannot flip-flop.
func (r *Registry) ConvergeCredential(id, failedKey, newKey string) bool {
    if newKey == "" || newKey == failedKey {
        return false
    }
    r.mu.Lock()
    e, ok := r.dynamic[id]
    if !ok || e.manifest.APIKey != failedKey {
        r.mu.Unlock()
        return false
    }
    e.manifest.APIKey = newKey
    r.invalidateHealthLocked(id)
    r.mu.Unlock()
    if convergeCredentialWarn.Allow(id + ":converge") {
        slog.Info("shell proxy credential converged: upstream 401 on dynamic credential; static api_key adopted (#669)",
            "id", id)
    }
    if err := r.save(); err != nil {
        slog.Error("shell manifest registry save failed after credential convergence", "path", r.path, "error", err)
    }
    return true
}

// ExtRouteFor reports the dynamic registration's own upstream + credential
// for one FULL gateway request path (#256). The static config may pin a
// module to a different upstream than the one the module self-registered
// (engine vs web bridge) — the endpoints the module declares in its ext
// fields (searchProviders/notifications endpoints, #250) live only on the
// self-registered upstream, so the proxy routes those paths there while
// everything else keeps the static upstream. Pages are deliberately NOT
// matched: they are SPA deep links (${entry}#${route}), not API paths.
// ok=false keeps the static upstream.
func (r *Registry) ExtRouteFor(id, path string) (string, string, bool) {
    r.mu.RLock()
    defer r.mu.RUnlock()
    e, ok := r.dynamic[id]
    if !ok || e.manifest.Upstream == "" {
        return "", "", false
    }
    // A declared endpoint may be gateway-absolute (/shell/<id>/api/...) or
    // module-relative (/api/...): match the full path AND the
    // proxy-relative form so both registration styles work.
    rel := "/" + strings.TrimPrefix(strings.TrimPrefix(path, "/shell/"+id+"/"), "/")
    if !manifestHasExtEndpoint(&e.manifest, path) && !manifestHasExtEndpoint(&e.manifest, rel) {
        return "", "", false
    }
    return e.manifest.Upstream, e.manifest.APIKey, true
}

// manifestHasExtEndpoint reports whether path matches a declared ext
// endpoint: exact, or a segment-boundary prefix (a search API may serve
// sub-resources under its endpoint root). Endpoints are validated
// gateway-absolute ("/...", no traversal) at registration; both
// gateway-absolute (/shell/<id>/api/...) and module-relative (/api/...)
// declaration styles are handled by ExtRouteFor normalizing the path.
func manifestHasExtEndpoint(m *config.ShellManifest, path string) bool {
    if path == "" {
        return false
    }
    for _, p := range m.SearchProviders {
        if extEndpointMatches(p.Endpoint, path) {
            return true
        }
    }
    for _, n := range m.Notifications {
        if extEndpointMatches(n.Endpoint, path) {
            return true
        }
    }
    return false
}

func extEndpointMatches(endpoint, path string) bool {
    if endpoint == "" {
        return false
    }
    return path == endpoint || strings.HasPrefix(path, endpoint+"/")
}

// RecordHealth stores both observation timestamps and the latest result.
// The explicit result breaks ties when consecutive wall-clock readings are
// equal, while retaining a prior success distinguishes unreachable from a
// static module that has never passed a health probe.
func (r *Registry) RecordHealth(id string, healthy bool) {
    r.mu.Lock()
    generation := r.healthGeneration[id]
    r.mu.Unlock()
    r.recordHealth(id, healthy, generation)
}

// recordHealth rejects observations from a registration generation that has
// since been removed. A current successful observation refreshes dynamic
// liveness in the same critical section; a discarded result cannot heartbeat
// a replacement registration.
func (r *Registry) recordHealth(id string, healthy bool, generation uint64) bool {
    r.mu.Lock()
    defer r.mu.Unlock()
    if generation != r.healthGeneration[id] {
        return false
    }
    now := time.Now()
    delete(r.healthVerificationRequired, id)
    r.lastHealthOK[id] = healthy
    if healthy {
        r.lastHealthy[id] = now
        if e, ok := r.dynamic[id]; ok {
            e.lastHeartbeat = now
        }
    } else {
        r.lastUnhealthy[id] = now
    }
    return true
}

func statusOf(e *entry, now time.Time, expiry time.Duration) Status {
    if now.Sub(e.lastHeartbeat) <= expiry {
        return StatusOnline
    }
    return StatusUnreachable
}

// checkEntryAllowlist enforces the entry origin whitelist (A7). Gateway-hosted
// relative entries (#223, PRD §5.1 prod convention) start with "/" and are
// always same-origin — allowed without an origin check, but path traversal
// ("..") is rejected. An empty allowlist means unrestricted — but
// config.Validate rejects shell.enabled with an empty list, so empty here
// only occurs in tests.
func (r *Registry) checkEntryAllowlist(entryURL string) error {
    if strings.HasPrefix(entryURL, "/") {
        if strings.Contains(entryURL, "..") {
            return fmt.Errorf("manifest entry %q must not contain path traversal", entryURL)
        }
        return nil
    }
    if len(r.allowlist) == 0 {
        return nil
    }
    u, err := url.Parse(entryURL)
    if err != nil || u.Scheme == "" || u.Host == "" {
        return fmt.Errorf("manifest entry %q is not a valid absolute URL or /shell/<id>/ relative path", entryURL)
    }
    origin := fmt.Sprintf("%s://%s", u.Scheme, u.Host)
    for _, allowed := range r.allowlist {
        if allowed == origin {
            return nil
        }
    }
    return fmt.Errorf("manifest entry origin %q: %w", origin, ErrEntryOriginNotAllowed)
}

// validateUpstreamURL gates the optional #232 dynamic routing fields: an
// upstream, when carried, must be an absolute http(s) URL (the proxy dials
// it directly).
func validateUpstreamURL(m config.ShellManifest) error {
    if m.Upstream == "" {
        return nil
    }
    u, err := url.Parse(m.Upstream)
    if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
        return fmt.Errorf("manifest %q upstream %q must be an absolute http(s) URL", m.ID, m.Upstream)
    }
    return nil
}

func validateManifest(m config.ShellManifest) error {
    if m.ID == "" {
        return fmt.Errorf("manifest id is required")
    }
    if m.Title == "" {
        return fmt.Errorf("manifest %q: title is required", m.ID)
    }
    if m.Path == "" {
        return fmt.Errorf("manifest %q: path is required", m.ID)
    }
    if m.Entry == "" {
        return fmt.Errorf("manifest %q: entry is required", m.ID)
    }
    if len(m.Devices) == 0 {
        return fmt.Errorf("manifest %q: devices is required", m.ID)
    }
    // #455 MT-1: `core` = product lines (agent-studio, design),
    // `governance` = admin consoles (security); platform/domain/infra/dev
    // stay for compatibility and future infra entries. Vocabulary lives in
    // config.ValidManifestCategory so static and dynamic validation agree.
    if !config.ValidManifestCategory(m.Category) {
        return fmt.Errorf("manifest %q: category %q must be core|governance|platform|domain|infra|dev", m.ID, m.Category)
    }
    for _, f := range m.PermissionsPolicy {
        switch f {
        case "microphone", "camera":
        default:
            return fmt.Errorf("manifest %q: permissions_policy feature %q must be microphone|camera", m.ID, f)
        }
    }
    // #675: deep-link routing mode for the shell host's path router.
    switch m.Router {
    case "", "hash", "path":
    default:
        return fmt.Errorf("manifest %q: router %q must be hash|path", m.ID, m.Router)
    }
    if err := validateManifestGroup(m); err != nil {
        return err
    }
    return validateManifestExt(m)
}

// groupIDPattern bounds the schema v2 group id (#297): stable lowercase
// slug shared by sibling modules (e.g. "fusion-office").
var groupIDPattern = regexp.MustCompile(`^[a-z0-9-]{1,64}$`)

// validateManifestGroup gates the schema v2 grouping fields (#297). Group is
// display-only aggregation — no group-level auth/RBAC rides on it, but the
// id shape must stay stable so the shell host can key its menu groups.
func validateManifestGroup(m config.ShellManifest) error {
    if m.Group == "" {
        return nil
    }
    if !groupIDPattern.MatchString(m.Group) {
        return fmt.Errorf("manifest %q: group %q must match ^[a-z0-9-]{1,64}$", m.ID, m.Group)
    }
    if len([]rune(m.GroupTitle)) > 128 {
        return fmt.Errorf("manifest %q: group_title exceeds 128 characters", m.ID)
    }
    if len([]rune(m.GroupTitleEn)) > 128 {
        return fmt.Errorf("manifest %q: group_title_en exceeds 128 characters", m.ID)
    }
    return nil
}

// maxShellExtEntries bounds each schema v1 ext array (#250) so a module
// cannot inflate the manifest list payload; the shell host caps at the
// same value on load.
const maxShellExtEntries = 32

// validateManifestExt gates the schema v1 ext fields (#250): endpoints must
// be gateway-absolute /... (the shell dials them same-origin), page routes
// are module-relative paths, and notification kinds use the host's
// vocabulary. Shape errors are rejected at registration, not silently
// dropped at shell load.
func validateManifestExt(m config.ShellManifest) error {
    if len(m.SearchProviders) > maxShellExtEntries {
        return fmt.Errorf("manifest %q: search_providers exceeds %d entries", m.ID, maxShellExtEntries)
    }
    for _, p := range m.SearchProviders {
        if p.ID == "" || p.Label == "" {
            return fmt.Errorf("manifest %q: search provider requires id and label", m.ID)
        }
        if err := validateGatewayAbsolutePath(p.Endpoint); err != nil {
            return fmt.Errorf("manifest %q: search provider %q endpoint: %w", m.ID, p.ID, err)
        }
    }
    if len(m.Pages) > maxShellExtEntries {
        return fmt.Errorf("manifest %q: pages exceeds %d entries", m.ID, maxShellExtEntries)
    }
    for _, p := range m.Pages {
        if p.Title == "" {
            return fmt.Errorf("manifest %q: page requires title", m.ID)
        }
        if err := validateGatewayAbsolutePath(p.Route); err != nil {
            return fmt.Errorf("manifest %q: page route %q: %w", m.ID, p.Route, err)
        }
        if strings.Contains(p.Route, "#") {
            return fmt.Errorf("manifest %q: page route %q must not contain '#'", m.ID, p.Route)
        }
        // #808: three-tier entry model pass-through validation.
        switch p.Tier {
        case "", "primary", "settings":
        default:
            return fmt.Errorf("manifest %q: page %q tier %q must be primary|settings", m.ID, p.Route, p.Tier)
        }
        if len(p.Landmark) > 64 {
            return fmt.Errorf("manifest %q: page %q landmark exceeds 64 chars", m.ID, p.Route)
        }
        for _, r := range p.Landmark {
            if r < 0x20 || r == 0x7f {
                return fmt.Errorf("manifest %q: page %q landmark must be printable", m.ID, p.Route)
            }
        }
    }
    if len(m.Notifications) > maxShellExtEntries {
        return fmt.Errorf("manifest %q: notifications exceeds %d entries", m.ID, maxShellExtEntries)
    }
    for _, n := range m.Notifications {
        if n.ID == "" || n.Label == "" {
            return fmt.Errorf("manifest %q: notification requires id and label", m.ID)
        }
        switch n.Kind {
        case "approvals", "runs", "engine", "tasks":
        default:
            return fmt.Errorf("manifest %q: notification kind %q must be approvals|runs|engine|tasks", m.ID, n.Kind)
        }
        if err := validateGatewayAbsolutePath(n.Endpoint); err != nil {
            return fmt.Errorf("manifest %q: notification %q endpoint: %w", m.ID, n.ID, err)
        }
    }
    if m.Home != nil {
        if len(m.Home.Cards) > maxShellExtEntries {
            return fmt.Errorf("manifest %q: home.cards exceeds %d entries", m.ID, maxShellExtEntries)
        }
        for _, c := range m.Home.Cards {
            if c.ID == "" || c.Title == "" {
                return fmt.Errorf("manifest %q: home card requires id and title", m.ID)
            }
            if err := validateGatewayAbsolutePath(c.Route); err != nil {
                return fmt.Errorf("manifest %q: home card %q route: %w", m.ID, c.ID, err)
            }
            if strings.Contains(c.Route, "#") {
                return fmt.Errorf("manifest %q: home card %q route must not contain '#'", m.ID, c.ID)
            }
        }
        if len(m.Home.Projects) > maxShellExtEntries {
            return fmt.Errorf("manifest %q: home.projects exceeds %d entries", m.ID, maxShellExtEntries)
        }
        for _, p := range m.Home.Projects {
            if p.ID == "" || p.Label == "" {
                return fmt.Errorf("manifest %q: home project requires id and label", m.ID)
            }
            if err := validateGatewayAbsolutePath(p.Endpoint); err != nil {
                return fmt.Errorf("manifest %q: home project %q endpoint: %w", m.ID, p.ID, err)
            }
        }
    }
    return nil
}

// validateGatewayAbsolutePath enforces the gateway-absolute path vocabulary
// shared with manifest entries: starts with "/", no traversal.
func validateGatewayAbsolutePath(p string) error {
    if !strings.HasPrefix(p, "/") {
        return fmt.Errorf("%q must be a gateway-absolute /... path", p)
    }
    if strings.Contains(p, "..") {
        return fmt.Errorf("%q must not contain path traversal", p)
    }
    return nil
}
