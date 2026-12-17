// Package attemptjournal provides a durable, idempotent local settlement
// journal for per-attempt token usage (#844). Every settled usage record is
// appended and fsynced BEFORE it is published downstream (cost ledger, quota),
// so a crash between commit and publication is recoverable on restart without
// double-publishing or losing exact usage.
package attemptjournal

import (
    "bufio"
    "bytes"
    "encoding/json"
    "fmt"
    "os"
    "sync"
    "time"
)

const (
    StatePending    = "pending"
    StatePublished  = "published"
    StateIncomplete = "incomplete"
    StateReconciled = "reconciled"
)

// Usage carries exact physical token counts for one upstream attempt.
type Usage struct {
    PromptTokens     int64 `json:"prompt_tokens,omitempty"`
    CachedTokens     int64 `json:"cached_tokens,omitempty"`
    CompletionTokens int64 `json:"completion_tokens,omitempty"`
}

// Record is one journal entry. Physical usage and billable usage are kept
// separate: an incomplete attempt records physical partials with zero
// billable usage until an authoritative reconciliation replaces it.
type Record struct {
    ClientRequestID   string    `json:"client_request_id"`
    UpstreamAttemptID string    `json:"upstream_attempt_id"`
    State             string    `json:"state"`
    Backend           string    `json:"backend,omitempty"`
    Model             string    `json:"model,omitempty"`
    Usage             Usage     `json:"usage"`
    Billable          Usage     `json:"billable,omitempty"`
    Reason            string    `json:"reason,omitempty"`
    Timestamp         time.Time `json:"timestamp"`
}

// Key is the idempotency key for one upstream attempt.
func Key(clientRequestID, upstreamAttemptID string) string {
    return clientRequestID + "\x00" + upstreamAttemptID
}

// Journal is an append-only JSONL file with per-record fsync and an in-memory
// settlement index. The file is compacted (rewritten from live state) when it
// grows beyond maxBytes.
type Journal struct {
    mu      sync.Mutex
    path    string
    maxBytes int64
    file    *os.File
    state   map[string]Record
}

// Open loads (or creates) the journal at path. A corrupt trailing record is
// quarantined to path+".corrupt" and the valid prefix is kept — a torn final
// write from a crash must not discard settled history.
func Open(path string, maxBytes int64) (*Journal, error) {
    if maxBytes <= 0 {
        maxBytes = 8 << 20
    }
    state := make(map[string]Record)
    blob, err := os.ReadFile(path)
    if err == nil {
        valid, corrupt := parseLines(blob)
        for _, rec := range valid {
            applyRecord(state, rec)
        }
        if len(corrupt) > 0 {
            if qErr := os.WriteFile(path+".corrupt", corrupt, 0o600); qErr != nil {
                return nil, fmt.Errorf("attempt journal quarantine write: %w", qErr)
            }
            // Rewrite the file with only the valid prefix so the corrupt
            // bytes never re-appear on the next append.
            if wErr := rewriteLocked(path, state); wErr != nil {
                return nil, fmt.Errorf("attempt journal corrupt-tail rewrite: %w", wErr)
            }
        }
    } else if !os.IsNotExist(err) {
        return nil, fmt.Errorf("attempt journal read: %w", err)
    }
    file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
    if err != nil {
        return nil, fmt.Errorf("attempt journal open: %w", err)
    }
    return &Journal{path: path, maxBytes: maxBytes, file: file, state: state}, nil
}

func parseLines(blob []byte) (valid []Record, corrupt []byte) {
    lines := bytes.Split(blob, []byte("\n"))
    for i, line := range lines {
        trimmed := bytes.TrimSpace(line)
        if len(trimmed) == 0 {
            continue
        }
        var rec Record
        if err := json.Unmarshal(trimmed, &rec); err != nil || rec.ClientRequestID == "" {
            corrupt = bytes.Join(lines[i:], []byte("\n"))
            return valid, corrupt
        }
        valid = append(valid, rec)
    }
    return valid, nil
}

// applyRecord folds one journal line into live state. Settlement precedence:
// pending/incomplete are superseded by published/reconciled and by a later
// exact settlement; duplicates and stale transitions are no-ops.
func applyRecord(state map[string]Record, rec Record) {
    key := Key(rec.ClientRequestID, rec.UpstreamAttemptID)
    current, ok := state[key]
    if ok && rankState(current.State) >= rankState(rec.State) {
        return
    }
    state[key] = rec
}

func rankState(state string) int {
    switch state {
    case StatePending:
        return 1
    case StateIncomplete:
        return 1
    case StatePublished:
        return 3
    case StateReconciled:
        return 4
    }
    return 0
}

func (j *Journal) append(rec Record) error {
    line, err := json.Marshal(rec)
    if err != nil {
        return err
    }
    line = append(line, '\n')
    if _, err := j.file.Write(line); err != nil {
        return fmt.Errorf("attempt journal append: %w", err)
    }
    if err := j.file.Sync(); err != nil {
        return fmt.Errorf("attempt journal fsync: %w", err)
    }
    if stat, sErr := j.file.Stat(); sErr == nil && stat.Size() > j.maxBytes {
        if cErr := j.compactLocked(); cErr != nil {
            return cErr
        }
    }
    return nil
}

func (j *Journal) compactLocked() error {
    // Only pending and incomplete records matter after a restart; published
    // and reconciled records are settled history and are dropped so the file
    // shrinks below maxBytes even under sustained traffic.
    live := make(map[string]Record)
    for key, rec := range j.state {
        if rec.State == StatePending || rec.State == StateIncomplete {
            live[key] = rec
        }
    }
    if err := rewriteLocked(j.path, live); err != nil {
        return err
    }
    file, err := os.OpenFile(j.path, os.O_WRONLY|os.O_APPEND, 0o600)
    if err != nil {
        return fmt.Errorf("attempt journal reopen after compaction: %w", err)
    }
    _ = j.file.Close()
    j.file = file
    return nil
}

func rewriteLocked(path string, state map[string]Record) error {
    tmp := path + ".tmp"
    file, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
    if err != nil {
        return fmt.Errorf("attempt journal compaction create: %w", err)
    }
    writer := bufio.NewWriter(file)
    for _, rec := range state {
        line, mErr := json.Marshal(rec)
        if mErr != nil {
            _ = file.Close()
            _ = os.Remove(tmp)
            return mErr
        }
        if _, wErr := writer.Write(append(line, '\n')); wErr != nil {
            _ = file.Close()
            _ = os.Remove(tmp)
            return wErr
        }
    }
    if err := writer.Flush(); err != nil {
        _ = file.Close()
        _ = os.Remove(tmp)
        return err
    }
    if err := file.Sync(); err != nil {
        _ = file.Close()
        _ = os.Remove(tmp)
        return err
    }
    if err := file.Close(); err != nil {
        return err
    }
    return os.Rename(tmp, path)
}

// CommitSettled durably records exact usage for an attempt before it is
// published downstream. Duplicate commits for the same key are idempotent
// no-ops that keep the first exact usage.
func (j *Journal) CommitSettled(rec Record) error {
    if rec.ClientRequestID == "" || rec.UpstreamAttemptID == "" {
        return fmt.Errorf("attempt journal settlement requires client_request_id and upstream_attempt_id")
    }
    j.mu.Lock()
    defer j.mu.Unlock()
    key := Key(rec.ClientRequestID, rec.UpstreamAttemptID)
    // Keep-first for repeat settlements (retry, duplicate terminator) and
    // published history; an incomplete partial IS superseded by a later
    // exact settlement (exact beats partial).
    if current, ok := j.state[key]; ok && current.State != StateIncomplete {
        return nil
    }
    rec.State = StatePending
    if rec.Timestamp.IsZero() {
        rec.Timestamp = time.Now()
    }
    if err := j.append(rec); err != nil {
        return err
    }
    j.state[key] = rec
    return nil
}

// MarkPublished records that the settled usage was published downstream.
func (j *Journal) MarkPublished(key string) error {
    j.mu.Lock()
    defer j.mu.Unlock()
    current, ok := j.state[key]
    if !ok {
        return fmt.Errorf("attempt journal: publish marker for unknown attempt %q", key)
    }
    if current.State != StatePending {
        return nil
    }
    marker := current
    marker.State = StatePublished
    if err := j.append(marker); err != nil {
        return err
    }
    j.state[key] = marker
    return nil
}

// CommitIncomplete durably records a partially observed attempt (disconnect,
// truncation) with zero billable usage: physical partials are never billed
// before an authoritative reconciliation.
func (j *Journal) CommitIncomplete(key string, partial Usage, backend, model, reason string) error {
    reqID, attemptID, ok := splitKey(key)
    if !ok {
        return fmt.Errorf("attempt journal: invalid incomplete key")
    }
    j.mu.Lock()
    defer j.mu.Unlock()
    if current, ok := j.state[key]; ok && rankState(current.State) > rankState(StateIncomplete) {
        return nil
    }
    rec := Record{
        ClientRequestID: reqID, UpstreamAttemptID: attemptID, State: StateIncomplete,
        Backend: backend, Model: model,
        Usage: partial, Billable: Usage{}, Reason: reason, Timestamp: time.Now(),
    }
    if err := j.append(rec); err != nil {
        return err
    }
    j.state[key] = rec
    return nil
}

// MarkReconciled replaces an incomplete attempt's usage with authoritative
// engine-reported counts. Reconciling an exactly settled attempt is a no-op.
func (j *Journal) MarkReconciled(key string, exact Usage) error {
    j.mu.Lock()
    defer j.mu.Unlock()
    current, ok := j.state[key]
    if !ok {
        return fmt.Errorf("attempt journal: reconcile for unknown attempt %q", key)
    }
    if current.State != StateIncomplete {
        return nil
    }
    rec := current
    rec.State = StateReconciled
    rec.Usage = exact
    rec.Billable = exact
    rec.Reason = ""
    if err := j.append(rec); err != nil {
        return err
    }
    j.state[key] = rec
    return nil
}

// Unpublished returns committed-but-unpublished exact settlements. These are
// the records a restart must publish exactly once.
func (j *Journal) Unpublished() []Record {
    j.mu.Lock()
    defer j.mu.Unlock()
    return j.recordsByState(StatePending)
}

// Incomplete returns attempts awaiting authoritative reconciliation.
func (j *Journal) Incomplete() []Record {
    j.mu.Lock()
    defer j.mu.Unlock()
    return j.recordsByState(StateIncomplete)
}

func (j *Journal) reconciledSnapshot() []Record {
    j.mu.Lock()
    defer j.mu.Unlock()
    return j.recordsByState(StateReconciled)
}

func (j *Journal) recordsByState(state string) []Record {
    out := []Record(nil)
    for _, rec := range j.state {
        if rec.State == state {
            out = append(out, rec)
        }
    }
    return out
}

// Recover replays every unpublished record through publish exactly once and
// marks it published. A publish failure aborts recovery with the record left
// unpublished so the next startup retries it.
func (j *Journal) Recover(publish func(Record) error) error {
    for _, rec := range j.Unpublished() {
        if err := publish(rec); err != nil {
            return fmt.Errorf("attempt journal recovery publish %q: %w", Key(rec.ClientRequestID, rec.UpstreamAttemptID), err)
        }
        if err := j.MarkPublished(Key(rec.ClientRequestID, rec.UpstreamAttemptID)); err != nil {
            return err
        }
    }
    return nil
}

// Close releases the journal file.
func (j *Journal) Close() error {
    j.mu.Lock()
    defer j.mu.Unlock()
    if j.file == nil {
        return nil
    }
    err := j.file.Close()
    j.file = nil
    return err
}

func splitKey(key string) (string, string, bool) {
    for i := 0; i < len(key); i++ {
        if key[i] == 0 {
            if i == 0 || i == len(key)-1 {
                return "", "", false
            }
            return key[:i], key[i+1:], true
        }
    }
    return "", "", false
}
