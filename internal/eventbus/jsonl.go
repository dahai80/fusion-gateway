package eventbus

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
)

// Recorder is the append-only JSONL sink for one or more sessions. Every
// Record call writes exactly one line; the file is never rewritten.
type Recorder struct {
	mu sync.Mutex
	w  io.Writer
	c  io.Closer
}

// NewRecorder wraps w (os.File allowed; Close closes it if it is a Closer).
func NewRecorder(w io.Writer) *Recorder {
	r := &Recorder{w: w}
	if c, ok := w.(io.Closer); ok {
		r.c = c
	}
	return r
}

// OpenRecorder creates (or appends to) a per-session JSONL file under dir.
func OpenRecorder(dir, sessionID string) (*Recorder, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("eventbus: create record dir: %w", err)
	}
	f, err := os.OpenFile(filepath.Join(dir, "session-"+sessionID+".jsonl"),
		os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, fmt.Errorf("eventbus: open record file: %w", err)
	}
	return NewRecorder(f), nil
}

// Record appends one envelope as a single JSON line. Marshaling here is
// infallible for well-formed envelopes; a marshal error is logged and
// skipped rather than corrupting the line stream.
func (r *Recorder) Record(e Envelope) {
	b, err := json.Marshal(e)
	if err != nil {
		slog.Error("eventbus envelope marshal failed", "type", e.Type, "error", err)
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, err := r.w.Write(append(b, '\n')); err != nil {
		slog.Error("eventbus record write failed", "session", e.SessionID, "error", err)
	}
}

// Close closes the underlying sink when it owns one.
func (r *Recorder) Close() error {
	if r.c == nil {
		return nil
	}
	return r.c.Close()
}

// LoadStream reads a full JSONL stream back as ordered envelopes.
func LoadStream(r io.Reader) ([]Envelope, error) {
	var out []Envelope
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var e Envelope
		if err := json.Unmarshal(line, &e); err != nil {
			return nil, fmt.Errorf("eventbus: replay decode line %d: %w", len(out)+1, err)
		}
		out = append(out, e)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("eventbus: replay scan: %w", err)
	}
	return out, nil
}
