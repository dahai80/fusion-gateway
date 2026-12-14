// Package trafficx implements API traffic record/replay for test determinism
// (keploy-inspired, KEPLOY_ADOPTION_PLAN Phase 2 — fusion-autotest issue #117
// follow-up). Record mode tees request/response pairs to JSONL session files;
// replay mode serves previously recorded responses without touching upstream
// backends, falling back to live proxy on miss.
//
// K2 safety principle: the traffic layer must never alter or break real
// traffic. Record mode is strictly observational (byte-identical responses).
// Replay mode is test-only and env-gated (FUSION_GW_TRAFFIC_DIR +
// FUSION_GW_TRAFFIC_MODE) — never enable it on a production gateway. Any
// internal error degrades to passthrough.
package trafficx

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	// ModeOff disables the traffic layer entirely (default).
	ModeOff = ""
	// ModeRecord tees traffic to JSONL files under the session dir.
	ModeRecord = "record"
	// ModeReplay serves recorded responses; misses fall through to live.
	ModeReplay = "replay"

	// maxBodyBytes caps captured request/response bodies (keploy BodyRef
	// lesson: unbounded bodies make stores unusable).
	maxBodyBytes = 8 << 20

	// ReplayHitHeader / ReplayMissHeader echo the replay decision so the
	// caller (fusion-autotest traffic compare) can verify mock consumption —
	// a replay pass with unexpected misses is a failed test, not a pass.
	ReplayHitHeader  = "X-Fusion-Replay"
	ReplayHitValue   = "hit"
	ReplayMissValue  = "miss"
	replayServedName = "X-Fusion-Replay-Served"
)

// Entry is one captured request/response pair.
type Entry struct {
	Timestamp   string            `json:"ts"`
	Method      string            `json:"method"`
	Path        string            `json:"path"`
	Query       string            `json:"query,omitempty"`
	ReqHeaders  map[string]string `json:"req_headers,omitempty"`
	ReqBody     string            `json:"req_body,omitempty"`
	Status      int               `json:"status"`
	RespHeaders map[string]string `json:"resp_headers,omitempty"`
	RespBody    string            `json:"resp_body,omitempty"`
}

func (e *Entry) key() string {
	h := sha256.Sum256([]byte(e.ReqBody))
	return e.Method + " " + e.Path + "?" + e.Query + "\n" + hex.EncodeToString(h[:])
}

// Session holds the traffic layer state. nil-safe: a nil *Session middleware
// is a passthrough.
type Session struct {
	mu     sync.Mutex
	mode   string
	dir    string
	file   *os.File
	index  map[string][]*Entry
	served map[string]int
	hits   int
	misses int
}

// NewSession returns a session rooted at dir (created if missing).
func NewSession(dir string) (*Session, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("trafficx: mkdir %s: %w", dir, err)
	}
	return &Session{dir: dir, index: map[string][]*Entry{}, served: map[string]int{}}, nil
}

// FromEnv builds a session from FUSION_GW_TRAFFIC_DIR /
// FUSION_GW_TRAFFIC_MODE. Returns (nil, nil) when the dir env is unset —
// callers treat nil as "traffic layer off".
func FromEnv() (*Session, error) {
	dir := os.Getenv("FUSION_GW_TRAFFIC_DIR")
	if strings.TrimSpace(dir) == "" {
		return nil, nil
	}
	s, err := NewSession(dir)
	if err != nil {
		return nil, err
	}
	if err := s.SetMode(os.Getenv("FUSION_GW_TRAFFIC_MODE")); err != nil {
		return nil, err
	}
	return s, nil
}

// SetMode switches the session mode. Switching to replay loads every JSONL
// file in the session dir into the in-memory index.
func (s *Session) SetMode(mode string) error {
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode != ModeOff && mode != ModeRecord && mode != ModeReplay {
		return fmt.Errorf("trafficx: unknown mode %q", mode)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.file != nil {
		_ = s.file.Close()
		s.file = nil
	}
	s.mode = mode
	if mode == ModeRecord {
		f, err := os.OpenFile(filepath.Join(s.dir, "session-"+fmt.Sprint(timeNowUnix())+".jsonl"),
			os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			return fmt.Errorf("trafficx: open session file: %w", err)
		}
		s.file = f
	}
	if mode == ModeReplay {
		if err := s.loadIndexLocked(); err != nil {
			return err
		}
	}
	return nil
}

// Mode reports the current mode.
func (s *Session) Mode() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mode
}

// Stats reports replay consumption counters (mock-consumption assertions).
func (s *Session) Stats() (hits, misses int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hits, s.misses
}

// Middleware wraps next with the traffic layer. Nil-safe passthrough.
func (s *Session) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s == nil {
			next.ServeHTTP(w, r)
			return
		}
		mode := s.Mode()
		switch mode {
		case ModeReplay:
			s.replay(next, w, r)
		case ModeRecord:
			s.record(next, w, r)
		default:
			next.ServeHTTP(w, r)
		}
	})
}

func (s *Session) replay(next http.Handler, w http.ResponseWriter, r *http.Request) {
	entry, ok := s.lookup(r)
	if !ok {
		s.mu.Lock()
		s.misses++
		s.mu.Unlock()
		w.Header().Set(ReplayHitHeader, ReplayMissValue)
		next.ServeHTTP(w, r)
		return
	}
	s.mu.Lock()
	s.hits++
	s.mu.Unlock()
	for k, v := range entry.RespHeaders {
		w.Header().Set(k, v)
	}
	w.Header().Set(ReplayHitHeader, ReplayHitValue)
	w.Header().Set(replayServedName, entry.Timestamp)
	w.WriteHeader(entry.Status)
	_, _ = io.WriteString(w, entry.RespBody)
}

func (s *Session) lookup(r *http.Request) (*Entry, bool) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes))
	if err != nil {
		return nil, false
	}
	_ = r.Body.Close()
	r.Body = io.NopCloser(strings.NewReader(string(body)))
	probe := &Entry{Method: r.Method, Path: r.URL.Path, Query: r.URL.RawQuery, ReqBody: string(body)}
	key := probe.key()
	s.mu.Lock()
	defer s.mu.Unlock()
	queue := s.index[key]
	if len(queue) == 0 {
		return nil, false
	}
	n := s.served[key]
	s.served[key] = n + 1
	return queue[n%len(queue)], true
}

func (s *Session) record(next http.Handler, w http.ResponseWriter, r *http.Request) {
	var reqBody string
	if r.Body != nil {
		b, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes))
		if err != nil {
			// K2: capture failure must not break the request.
			next.ServeHTTP(w, r)
			return
		}
		reqBody = string(b)
		r.Body = io.NopCloser(strings.NewReader(string(b)))
	}
	rec := &captureWriter{ResponseWriter: w, status: http.StatusOK, headers: map[string]string{}}
	next.ServeHTTP(rec, r)
	if rec.status == http.StatusSwitchingProtocols {
		// Streaming/websocket upgrades cannot be captured meaningfully.
		return
	}
	entry := &Entry{
		Timestamp:   timeNowRFC3339(),
		Method:      r.Method,
		Path:        r.URL.Path,
		Query:       r.URL.RawQuery,
		ReqHeaders:  snapshotHeaders(r.Header),
		ReqBody:     reqBody,
		Status:      rec.status,
		RespHeaders: rec.headers,
		RespBody:    rec.body.String(),
	}
	s.append(entry)
}

func (s *Session) append(e *Entry) {
	line, err := json.Marshal(e)
	if err != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.file == nil || s.mode != ModeRecord {
		return
	}
	if _, err := s.file.Write(append(line, '\n')); err != nil {
		return
	}
}

type captureWriter struct {
	http.ResponseWriter
	status  int
	headers map[string]string
	body    strings.Builder
	wrote   bool
}

func (c *captureWriter) WriteHeader(code int) {
	if !c.wrote {
		c.status = code
		c.wrote = true
	}
	for k, vs := range c.Header() {
		if len(vs) > 0 {
			c.headers[k] = vs[0]
		}
	}
	c.ResponseWriter.WriteHeader(code)
}

func (c *captureWriter) Write(b []byte) (int, error) {
	if !c.wrote {
		c.WriteHeader(http.StatusOK)
	}
	c.body.Write(b)
	return c.ResponseWriter.Write(b)
}

func (c *captureWriter) Flush() {
	if f, ok := c.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (s *Session) loadIndexLocked() error {
	s.index = map[string][]*Entry{}
	s.served = map[string]int{}
	files, err := filepath.Glob(filepath.Join(s.dir, "*.jsonl"))
	if err != nil {
		return fmt.Errorf("trafficx: glob %s: %w", s.dir, err)
	}
	sort.Strings(files)
	for _, f := range files {
		fh, err := os.Open(f)
		if err != nil {
			continue
		}
		scanner := bufio.NewScanner(fh)
		scanner.Buffer(make([]byte, 0, 1<<20), maxBodyBytes*2)
		for scanner.Scan() {
			var e Entry
			if err := json.Unmarshal(scanner.Bytes(), &e); err != nil {
				// Corrupt line: skip, never fail the load (partial capture
				// files are normal under crash-safe append).
				continue
			}
			key := e.key()
			s.index[key] = append(s.index[key], &e)
		}
		_ = fh.Close()
	}
	return nil
}

func snapshotHeaders(h http.Header) map[string]string {
	out := map[string]string{}
	for k, vs := range h {
		if len(vs) > 0 {
			out[k] = vs[0]
		}
	}
	return out
}

func timeNowUnix() int64      { return time.Now().Unix() }
func timeNowRFC3339() string  { return time.Now().UTC().Format(time.RFC3339) }
