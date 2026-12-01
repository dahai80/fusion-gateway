package server

import (
    "net/http"
    "net/http/httptest"
    "testing"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/adapter"
    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/correlation"
    "github.com/fusion-gateway/fusion-gateway/internal/hardware"
    "github.com/fusion-gateway/fusion-gateway/internal/router"
    "github.com/fusion-gateway/fusion-gateway/internal/tokenizer"
)

// newTestServer755 mirrors the ops_689 harness: a minimal Server with
// withMiddleware usable directly.
func newTestServer755(t *testing.T, enabled bool) (*Server, *correlation.Memory) {
    t.Helper()
    cfg := config.DefaultConfig()
    cfg.Correlation.Enabled = enabled
    snap := &config.ConfigSnapshot{Config: cfg, LoadedAt: time.Now()}
    restore := config.SetGlobalSnapshotForTest(snap)
    t.Cleanup(restore)
    hwCollector := hardware.NewCollector(&cfg.Hardware)
    s := &Server{
        cfg:         snap,
        pool:        adapter.NewPool(),
        hwCollector: hwCollector,
        router:      router.NewEngine(snap, hwCollector),
        tokEngine:   tokenizer.NewEngine(&cfg.Tokenizer, ""),
        startTime:   time.Now(),
        version:     "test-ver",
        activeReqs:  newActiveRequests(),
    }
    s.middlewareChain = func(next http.Handler) http.Handler { return next }
    mem := correlation.NewMemory(100)
    if enabled {
        s.correlation = mem
    }
    return s, mem
}

// Test755_OptInOn records metadata rows with correlation ids and echoes the
// id back; a client id is honored verbatim, a missing one is minted.
func Test755_OptInOn(t *testing.T) {
    s, mem := newTestServer755(t, true)
    handler := s.withMiddleware(func(w http.ResponseWriter, r *http.Request) {
        w.WriteHeader(http.StatusOK)
    })

    rec := httptest.NewRecorder()
    req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
    req.Header.Set("X-Fusion-Correlation-Id", "cid-client-1")
    handler(rec, req)

    if got := rec.Header().Get(correlation.HeaderName); got != "cid-client-1" {
        t.Fatalf("correlation id echo = %q, want cid-client-1", got)
    }
    rows, err := mem.GetByID("cid-client-1", 0)
    if err != nil || len(rows) != 1 {
        t.Fatalf("rows for cid-client-1 = %d, err %v", len(rows), err)
    }
    row := rows[0]
    if row.StatusCode != 200 || !row.Success || row.RequestType == "" {
        t.Fatalf("metadata incomplete: %+v", row)
    }
    if row.Tenant != "anonymous" {
        t.Fatalf("tenant fallback = %q, want anonymous", row.Tenant)
    }
    if row.CorrelationID != "cid-client-1" {
        t.Fatalf("correlation id mismatch: %q", row.CorrelationID)
    }

    // No client header: a fresh id is minted, echoed, and recorded.
    rec2 := httptest.NewRecorder()
    req2 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
    handler(rec2, req2)
    minted := rec2.Header().Get(correlation.HeaderName)
    if minted == "" || minted == "cid-client-1" {
        t.Fatalf("minted id wrong: %q", minted)
    }
    mintedRows, _ := mem.GetByID(minted, 0)
    if len(mintedRows) != 1 {
        t.Fatalf("minted id not recorded: %d rows", len(mintedRows))
    }

    // Same id again (retry/multi-turn): GetByID returns both calls.
    rec3 := httptest.NewRecorder()
    req3 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
    req3.Header.Set("X-Fusion-Correlation-Id", "cid-client-1")
    handler(rec3, req3)
    if got, _ := mem.GetByID("cid-client-1", 0); len(got) != 2 {
        t.Fatalf("same-id accumulation = %d rows, want 2", len(got))
    }
}

// Test755_OptInOff is the byte-identical gate: disabled means no correlation
// header on the response and zero writes, even when a store is wired.
func Test755_OptInOff(t *testing.T) {
    s, mem := newTestServer755(t, false)
    // Wire the store anyway: the enabled flag alone must gate everything.
    s.correlation = mem
    handler := s.withMiddleware(func(w http.ResponseWriter, r *http.Request) {
        w.WriteHeader(http.StatusOK)
    })
    rec := httptest.NewRecorder()
    req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
    req.Header.Set("X-Fusion-Correlation-Id", "cid-off")
    handler(rec, req)
    if got := rec.Header().Get(correlation.HeaderName); got != "" {
        t.Fatalf("disabled plane must not echo the header, got %q", got)
    }
    rows, _ := mem.GetByID("cid-off", 0)
    if len(rows) != 0 {
        t.Fatalf("disabled plane wrote %d rows, want 0", len(rows))
    }
    // And the nil-store path (default deployment) stays panic-free.
    s2, _ := newTestServer755(t, true)
    s2.correlation = nil
    handler2 := s2.withMiddleware(func(w http.ResponseWriter, r *http.Request) {
        w.WriteHeader(http.StatusOK)
    })
    handler2(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil))
}

// Test755_PollsExcluded: high-frequency polls never enter the correlation
// store (same flood rule as the request log, #351).
func Test755_PollsExcluded(t *testing.T) {
    s, mem := newTestServer755(t, true)
    handler := s.withMiddleware(func(w http.ResponseWriter, r *http.Request) {
        w.WriteHeader(http.StatusOK)
    })
    rec := httptest.NewRecorder()
    req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
    req.Header.Set("X-Fusion-Correlation-Id", "cid-poll")
    handler(rec, req)
    if got := rec.Header().Get(correlation.HeaderName); got != "" {
        t.Fatalf("polls must not get a correlation header, got %q", got)
    }
    rows, _ := mem.GetByID("cid-poll", 0)
    if len(rows) != 0 {
        t.Fatalf("polls must not be recorded, got %d rows", len(rows))
    }
}
