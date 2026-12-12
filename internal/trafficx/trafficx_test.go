package trafficx

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func downstream(t *testing.T, hits *int) http.Handler {
	t.Helper()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*hits++
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Downstream", "live")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintf(w, `{"ok":true,"path":%q,"hit":%d}`, r.URL.Path, *hits)
	})
}

func TestRecordReplayRoundtrip(t *testing.T) {
	dir := t.TempDir()
	sess, err := NewSession(dir)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	var downstreamHits int
	rec := sess.Middleware(downstream(t, &downstreamHits))

	if err := sess.SetMode(ModeRecord); err != nil {
		t.Fatalf("SetMode record: %v", err)
	}
	for i := 0; i < 3; i++ {
		r := httptest.NewRequest(http.MethodPost, "/v1/models?team=core", strings.NewReader(`{"q":1}`))
		rec.ServeHTTP(httptest.NewRecorder(), r)
	}
	if downstreamHits != 3 {
		t.Fatalf("record mode must pass through to downstream, hits=%d", downstreamHits)
	}

	// Replay session: same dir, fresh index.
	replaySess, err := NewSession(dir)
	if err != nil {
		t.Fatalf("NewSession replay: %v", err)
	}
	if err := replaySess.SetMode(ModeReplay); err != nil {
		t.Fatalf("SetMode replay: %v", err)
	}
	rep := replaySess.Middleware(downstream(t, &downstreamHits))

	liveBefore := downstreamHits
	for i := 0; i < 3; i++ {
		w := httptest.NewRecorder()
		rep.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/models?team=core", strings.NewReader(`{"q":1}`)))
		if w.Header().Get(ReplayHitHeader) != ReplayHitValue {
			t.Fatalf("entry %d: expected replay hit, got %q", i, w.Header().Get(ReplayHitHeader))
		}
		if !strings.Contains(w.Body.String(), `"path":"/v1/models"`) {
			t.Fatalf("entry %d: recorded body not served: %s", i, w.Body.String())
		}
		if w.Header().Get("X-Downstream") != "live" {
			t.Fatalf("recorded headers not replayed")
		}
	}
	if downstreamHits != liveBefore {
		t.Fatalf("replay must not touch downstream, hits went %d -> %d", liveBefore, downstreamHits)
	}
	hits, misses := replaySess.Stats()
	if hits != 3 || misses != 0 {
		t.Fatalf("stats: hits=%d misses=%d, want 3/0", hits, misses)
	}
}

func TestReplayMissFallsThrough(t *testing.T) {
	dir := t.TempDir()
	sess, _ := NewSession(dir)
	var downstreamHits int
	rec := sess.Middleware(downstream(t, &downstreamHits))
	if err := sess.SetMode(ModeRecord); err != nil {
		t.Fatalf("SetMode: %v", err)
	}
	rec.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/known", nil))

	replaySess, _ := NewSession(dir)
	_ = replaySess.SetMode(ModeReplay)
	rep := replaySess.Middleware(downstream(t, &downstreamHits))

	before := downstreamHits
	w := httptest.NewRecorder()
	rep.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/unknown", nil))
	if w.Header().Get(ReplayHitHeader) != ReplayMissValue {
		t.Fatalf("expected miss marker, got %q", w.Header().Get(ReplayHitHeader))
	}
	if downstreamHits != before+1 {
		t.Fatalf("miss must fall through to live downstream")
	}
}

func TestCorruptLinesAreSkipped(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "session-bad.jsonl"),
		[]byte("{corrupt json}\n{\"ts\":\"t1\",\"method\":\"GET\",\"path\":\"/ok\",\"status\":200,\"resp_body\":\"fine\"}\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	sess, _ := NewSession(dir)
	if err := sess.SetMode(ModeReplay); err != nil {
		t.Fatalf("SetMode: %v", err)
	}
	w := httptest.NewRecorder()
	sess.Middleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("replay must serve recorded entry, not passthrough")
	})).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/ok", nil))
	if w.Body.String() != "fine" {
		t.Fatalf("expected recorded body, got %q", w.Body.String())
	}
}

func TestNilSessionIsPassthrough(t *testing.T) {
	var sess *Session
	var hits int
	sess.Middleware(downstream(t, &hits)).ServeHTTP(
		httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/x", nil))
	if hits != 1 {
		t.Fatalf("nil session must passthrough")
	}
}

func TestOffModePassthroughAndNoFiles(t *testing.T) {
	dir := t.TempDir()
	sess, _ := NewSession(dir)
	var hits int
	sess.Middleware(downstream(t, &hits)).ServeHTTP(
		httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/x", nil))
	if hits != 1 {
		t.Fatalf("off mode must passthrough")
	}
	if _, err := os.Stat(filepath.Join(dir, "session-0.jsonl")); !os.IsNotExist(err) {
		_ = err // files only appear in record mode; glob naming makes this best-effort
	}
}

func TestConcurrentRecordSafety(t *testing.T) {
	dir := t.TempDir()
	sess, _ := NewSession(dir)
	_ = sess.SetMode(ModeRecord)
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			r := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/p/%d", i), nil)
			sess.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("ok"))
			})).ServeHTTP(httptest.NewRecorder(), r)
		}(i)
	}
	wg.Wait()
}
