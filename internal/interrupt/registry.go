package interrupt

import (
    "encoding/json"
    "log/slog"
    "sync"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/eventbus"
)

// Result (#951): outcome of pushing a decision at a session.
type Result struct {
    Applied     bool
    FenceReason string
    Level       Level
}

// Registry (#951): session-id -> eventbus Session map shared by the
// interrupt endpoint, plus the shared Arbiter. Sessions are created on
// first sight; cleanup is the caller's concern (TTL reaper or drop).
type Registry struct {
    mu       sync.Mutex
    sessions map[string]*eventbus.Session
    arbiter  *Arbiter
}

// NewRegistry builds an empty registry with a fresh Arbiter.
func NewRegistry() *Registry {
    return &Registry{
        sessions: make(map[string]*eventbus.Session),
        arbiter:  NewArbiter(nil),
    }
}

// Put registers (or replaces) a session under id.
func (r *Registry) Put(id string, s *eventbus.Session) {
    r.mu.Lock()
    defer r.mu.Unlock()
    r.sessions[id] = s
}

// Get returns the session for id (nil when unknown).
func (r *Registry) Get(id string) *eventbus.Session {
    r.mu.Lock()
    defer r.mu.Unlock()
    return r.sessions[id]
}

// Arbiter exposes the shared dedup arbiter.
func (r *Registry) Arbiter() *Arbiter {
    return r.arbiter
}

// ApplyDecision pushes a deduped decision at the named session. Drop-level
// decisions never reach the session (they are classifier noise, not
// interrupt signals); every other level maps onto the #946 Signal contract
// and rides Session.Interrupt's epoch fence.
func (r *Registry) ApplyDecision(sessionID string, in Input, d Decision) Result {
    if d.Level == LevelDrop {
        return Result{Applied: false, Level: d.Level}
    }
    r.mu.Lock()
    sess := r.sessions[sessionID]
    r.mu.Unlock()
    if sess == nil {
        return Result{Applied: false, FenceReason: "unknown_session", Level: d.Level}
    }
    sig := eventbus.Signal{Level: eventbus.InterruptLevel(d.Level), OriginEpoch: in.ActiveEpoch}
    if d.Level == LevelAppend {
        sig.Payload = appendPayload(in, d)
    }
    applied, reason := sess.Interrupt(sig)
    slog.Info("interrupt decision applied",
        "session", sessionID, "level", d.Level, "stage", d.Stage,
        "reason", d.Reason, "applied", applied, "fence", reason)
    return Result{Applied: applied, FenceReason: reason, Level: d.Level}
}

// appendPayload wraps the utterance as the blackboard APPEND payload
// (idempotent upsert keying is the executor's contract — the payload
// carries utterance_id + text).
func appendPayload(in Input, d Decision) []byte {
    payload := map[string]any{
        "utterance_id":  in.Utterance.ID,
        "text":          in.Utterance.Text,
        "origin_reason": d.Reason,
        "ts":            time.Now().UTC().Format(time.RFC3339Nano),
    }
    b, err := json.Marshal(payload)
    if err != nil {
        return []byte("{}")
    }
    return b
}
