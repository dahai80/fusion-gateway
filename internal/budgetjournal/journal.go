// Package budgetjournal provides the durable task-budget ledger (#950).
// Every reservation, settlement and release is appended and fsynced BEFORE
// it affects the admission decision's visible state, so a restart (or crash)
// replays to the exact same budget position: settled spend survives, open
// reservations stay held (fail-closed over-count, never under-count).
package budgetjournal

import (
    "bufio"
    "bytes"
    "encoding/json"
    "fmt"
    "log/slog"
    "os"
    "path/filepath"
    "strings"
    "sync"
    "time"
)

const (
    KindReserve = "reserve"
    KindSettle  = "settle"
    KindRelease = "release"
)

// Record is one journal line. Tokens on a reserve is the estimated charge;
// on a settle it is the actual usage that replaces the reservation.
type Record struct {
    TaskID    string    `json:"task_id"`
    AttemptID string    `json:"attempt_id,omitempty"`
    Kind      string    `json:"kind"`
    Tokens    int64     `json:"tokens,omitempty"`
    CostUSD   float64   `json:"cost_usd,omitempty"`
    Timestamp time.Time `json:"timestamp"`
}

// Reservation is one in-flight attempt's held charge.
type Reservation struct {
    Tokens  int64
    CostUSD float64
    At      time.Time
}

// Entry is one task's durable budget position.
type Entry struct {
    SettledTokens int64
    SettledCost   float64
    Reservations  map[string]Reservation
}

func (e *Entry) reservedTokens() int64 {
    var n int64
    for _, r := range e.Reservations {
        n += r.Tokens
    }
    return n
}

// ReservedTokens is the sum of open reservation estimates for the task.
func (e *Entry) ReservedTokens() int64 { return e.reservedTokens() }

// Journal is an append-only JSONL file with per-record fsync and an in-memory
// replay state. The file is compacted (rewritten from live state) when it
// grows beyond maxBytes.
type Journal struct {
    mu       sync.Mutex
    path     string
    maxBytes int64
    file     *os.File
    size     int64
    state    map[string]*Entry
    seen     map[string]struct{}
}

// Open loads (or creates) the journal at path, replaying all valid records.
// A torn trailing write is quarantined to path+".corrupt" and the valid
// prefix is kept. A leading "~" is expanded to the user's home directory —
// config values like store.data_dir arrive unexpanded (the #633 trap: viper
// does no tilde expansion, so a literal "~" directory would be created
// under the working directory).
func Open(path string, maxBytes int64) (*Journal, error) {
    if path == "~" || strings.HasPrefix(path, "~/") {
        home, err := os.UserHomeDir()
        if err != nil {
            return nil, fmt.Errorf("budget journal home dir: %w", err)
        }
        path = filepath.Join(home, strings.TrimPrefix(path, "~"))
    }
    if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
        return nil, fmt.Errorf("budget journal mkdir: %w", err)
    }
    blob, err := os.ReadFile(path)
    if err != nil && !os.IsNotExist(err) {
        return nil, fmt.Errorf("budget journal read: %w", err)
    }
    j := &Journal{
        path:     path,
        maxBytes: maxBytes,
        state:    make(map[string]*Entry),
        seen:     make(map[string]struct{}),
    }
    valid, corrupt := parseLines(blob)
    if len(corrupt) > 0 {
        if qerr := os.WriteFile(path+".corrupt", corrupt, 0o644); qerr != nil {
            slog.Warn("budget journal: corrupt-tail quarantine failed", "error", qerr)
        }
        slog.Warn("budget journal: quarantined corrupt trailing bytes", "bytes", len(corrupt), "path", path)
    }
    for _, rec := range valid {
        j.apply(rec)
    }
    f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
    if err != nil {
        return nil, fmt.Errorf("budget journal open: %w", err)
    }
    j.file = f
    j.size = int64(len(validBytes(valid, corrupt)))
    return j, nil
}

func validBytes(valid []Record, corrupt []byte) []byte {
    var buf bytes.Buffer
    enc := json.NewEncoder(&buf)
    for _, rec := range valid {
        _ = enc.Encode(rec)
    }
    buf.Write(corrupt)
    return buf.Bytes()
}

// parseLines splits the file into valid records and the corrupt tail.
// Corrupt bytes anywhere after the last fully valid line are treated as tail.
func parseLines(blob []byte) (valid []Record, corrupt []byte) {
    if len(blob) == 0 {
        return nil, nil
    }
    lines := bytes.Split(blob, []byte("\n"))
    consumed := 0
    for i, line := range lines {
        trimmed := bytes.TrimSpace(line)
        if len(trimmed) == 0 {
            if i == len(lines)-1 {
                consumed += len(line) + 1
                continue
            }
            break
        }
        var rec Record
        if err := json.Unmarshal(trimmed, &rec); err != nil || rec.TaskID == "" || rec.Kind == "" {
            break
        }
        valid = append(valid, rec)
        consumed += len(line) + 1
    }
    if consumed < len(blob) {
        corrupt = append(corrupt, blob[consumed:]...)
    }
    return valid, corrupt
}

func (j *Journal) entry(taskID string) *Entry {
    e, ok := j.state[taskID]
    if !ok {
        e = &Entry{Reservations: make(map[string]Reservation)}
        j.state[taskID] = e
    }
    return e
}

// apply folds one record into the in-memory state (also the replay rule).
func (j *Journal) apply(rec Record) {
    dedupKey := rec.AttemptID + "\x00" + rec.Kind
    switch rec.Kind {
    case KindReserve:
        // Re-reserve of the same attempt overwrites — never double-counts.
        j.entry(rec.TaskID).Reservations[rec.AttemptID] = Reservation{
            Tokens: rec.Tokens, CostUSD: rec.CostUSD, At: rec.Timestamp,
        }
        j.seen[dedupKey] = struct{}{}
    case KindSettle:
        // Idempotent: a retried settle (crash between append and apply, or
        // replay after partial compaction) lands exactly once.
        if _, dup := j.seen[dedupKey]; dup {
            return
        }
        j.seen[dedupKey] = struct{}{}
        e := j.entry(rec.TaskID)
        delete(e.Reservations, rec.AttemptID)
        e.SettledTokens += rec.Tokens
        e.SettledCost += rec.CostUSD
    case KindRelease:
        // Naturally idempotent (delete of a possibly-absent key); no dedup —
        // a re-reserve after release must be releasable again.
        delete(j.entry(rec.TaskID).Reservations, rec.AttemptID)
    default:
        slog.Warn("budget journal: unknown record kind ignored", "kind", rec.Kind, "task", rec.TaskID)
    }
}

// Append fsyncs one record to disk, then folds it into the in-memory state.
func (j *Journal) Append(rec Record) error {
    if rec.Timestamp.IsZero() {
        rec.Timestamp = time.Now()
    }
    line, err := json.Marshal(rec)
    if err != nil {
        return fmt.Errorf("budget journal marshal: %w", err)
    }
    line = append(line, '\n')
    j.mu.Lock()
    defer j.mu.Unlock()
    if _, err := j.file.Write(line); err != nil {
        return fmt.Errorf("budget journal write: %w", err)
    }
    if err := j.file.Sync(); err != nil {
        return fmt.Errorf("budget journal fsync: %w", err)
    }
    j.size += int64(len(line))
    j.apply(rec)
    j.compactLocked()
    return nil
}

func (j *Journal) compactLocked() {
    if j.maxBytes <= 0 || j.size < j.maxBytes {
        return
    }
    if err := j.rewriteLocked(); err != nil {
        slog.Warn("budget journal: compaction failed; file keeps growing", "error", err, "path", j.path)
    }
}

// writeRecord encodes one record and writes it, returning the byte count.
func writeRecord(w *bufio.Writer, rec Record) int64 {
    line, err := json.Marshal(rec)
    if err != nil {
        return 0
    }
    line = append(line, '\n')
    n, _ := w.Write(line)
    return int64(n)
}

// rewriteLocked rewrites the file as a minimal snapshot: one settle record
// per task's accumulated totals plus one reserve record per open reservation.
func (j *Journal) rewriteLocked() error {
    tmp := j.path + ".tmp"
    f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
    if err != nil {
        return err
    }
    w := bufio.NewWriter(f)
    now := time.Now()
    var size int64
    for taskID, e := range j.state {
        if e.SettledTokens != 0 || e.SettledCost != 0 {
            rec := Record{TaskID: taskID, AttemptID: "compact", Kind: KindSettle, Tokens: e.SettledTokens, CostUSD: e.SettledCost, Timestamp: now}
            // "compact" attempt ids settle idempotently; a later real settle
            // for the same attempt id cannot collide (attempt ids are request
            // ids / uuids, never the literal "compact").
            size += writeRecord(w, rec)
        }
        for attemptID, r := range e.Reservations {
            rec := Record{TaskID: taskID, AttemptID: attemptID, Kind: KindReserve, Tokens: r.Tokens, CostUSD: r.CostUSD, Timestamp: r.At}
            size += writeRecord(w, rec)
        }
    }
    if err := w.Flush(); err != nil {
        f.Close()
        return err
    }
    if err := f.Sync(); err != nil {
        f.Close()
        return err
    }
    if err := f.Close(); err != nil {
        return err
    }
    if err := os.Rename(tmp, j.path); err != nil {
        return err
    }
    j.size = size
    if err := j.file.Close(); err != nil {
        return err
    }
    f2, err := os.OpenFile(j.path, os.O_WRONLY|os.O_APPEND, 0o644)
    if err != nil {
        return err
    }
    j.file = f2
    slog.Info("budget journal compacted", "path", j.path, "bytes", size, "tasks", len(j.state))
    return nil
}

// compactIfNeeded forces a compaction pass (test hook; Append compacts
// automatically once size crosses maxBytes).
func (j *Journal) compactIfNeeded() error {
    j.mu.Lock()
    defer j.mu.Unlock()
    return j.rewriteLocked()
}

// Entry returns a copy of the task's durable budget position.
func (j *Journal) Entry(taskID string) (Entry, bool) {
    j.mu.Lock()
    defer j.mu.Unlock()
    e, ok := j.state[taskID]
    if !ok {
        return Entry{}, false
    }
    cp := Entry{SettledTokens: e.SettledTokens, SettledCost: e.SettledCost, Reservations: make(map[string]Reservation, len(e.Reservations))}
    for k, r := range e.Reservations {
        cp.Reservations[k] = r
    }
    return cp, true
}

// Tasks reports the number of tracked tasks (admin introspection).
func (j *Journal) Tasks() int {
    j.mu.Lock()
    defer j.mu.Unlock()
    return len(j.state)
}

// Close flushes and closes the underlying file.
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

// openAppend opens the journal file for appending (test helper).
func openAppend(path string) (*os.File, error) {
    return os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o644)
}
