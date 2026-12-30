package adapter

import (
    "bytes"
    "context"
    "log/slog"
    "net/http"
    "net/http/httptest"
    "strings"
    "sync"
    "sync/atomic"
    "testing"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
)

// captureHandler records slog records at Error level carrying msg.
type captureHandler struct {
    mu      sync.Mutex
    records []slog.Record
}

func (h *captureHandler) Enabled(_ context.Context, _ slog.Level) bool { return true }
func (h *captureHandler) Handle(_ context.Context, r slog.Record) error {
    h.mu.Lock()
    defer h.mu.Unlock()
    h.records = append(h.records, r)
    return nil
}
func (h *captureHandler) WithAttrs(attrs []slog.Attr) slog.Handler { return h }
func (h *captureHandler) WithGroup(name string) slog.Handler       { return h }

func (h *captureHandler) countMsg(prefix string) int {
    h.mu.Lock()
    defer h.mu.Unlock()
    n := 0
    for _, r := range h.records {
        if r.Level == slog.LevelError && strings.Contains(r.Message, prefix) {
            n++
        }
    }
    return n
}

func newCapturingLogger() *captureHandler {
    h := &captureHandler{}
    slog.SetDefault(slog.New(h))
    return h
}

// #1008: a 401 from the engine during model refresh is a config drift, not a
// transient failure — the refresh loop retries every 5s and buried one drift
// under ~5k identical WARN lines a day. After the first 401 the provider must
// back off (skip upstream calls) and raise ONE distinct ERROR instead of a
// WARN per attempt.
func TestRefreshModelSet_Auth401BacksOffAndSingleError(t *testing.T) {
    handler := newCapturingLogger()
    defer slog.SetDefault(slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)))

    var hits atomic.Int64
    srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        if r.URL.Path == "/v1/models" {
            hits.Add(1)
            w.WriteHeader(http.StatusUnauthorized)
            _, _ = w.Write([]byte(`{"error":{"message":"Invalid API key","type":"authentication_error"}}`))
            return
        }
        w.WriteHeader(http.StatusUnauthorized)
    }))
    defer srv.Close()

    p := NewFusionMLXProvider(config.BackendConfig{Type: "fusion-mlx", BaseURL: srv.URL}, config.RoutingConfig{})
    ctx := context.Background()
    for i := 0; i < 8; i++ {
        if p.RefreshModelSet(ctx) {
            t.Fatalf("refresh must fail while auth is rejected, iteration %d", i)
        }
    }
    // First call hits upstream; the rest must short-circuit inside the
    // backoff window (no upstream hit, no log line).
    if got := hits.Load(); got != 1 {
        t.Fatalf("expected exactly 1 upstream hit under backoff, got %d", got)
    }
    if n := handler.countMsg("backend auth rejected"); n != 1 {
        t.Fatalf("expected exactly 1 auth ERROR, got %d", n)
    }
}

// #1008: backoff must not be permanent — once the operator fixes the key, the
// provider probes upstream again (after the backoff window) and a success
// resets the failure state entirely.
func TestRefreshModelSet_AuthBackoffRecoversAfterKeyFix(t *testing.T) {
    newCapturingLogger()
    defer slog.SetDefault(slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)))

    oldBase := authBackoffBase
    authBackoffBase = 5 * time.Millisecond
    defer func() { authBackoffBase = oldBase }()

    var hits atomic.Int64
    srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        if r.URL.Path != "/v1/models" {
            w.WriteHeader(http.StatusOK)
            _, _ = w.Write([]byte(`{}`))
            return
        }
        n := hits.Add(1)
        if n <= 2 {
            w.WriteHeader(http.StatusUnauthorized)
            return
        }
        _, _ = w.Write([]byte(`{"data":[{"id":"m1","object":"model"}]}`))
    }))
    defer srv.Close()

    p := NewFusionMLXProvider(config.BackendConfig{Type: "fusion-mlx", BaseURL: srv.URL}, config.RoutingConfig{})
    ctx := context.Background()
    deadline := time.Now().Add(5 * time.Second)
    ok := false
    for time.Now().Before(deadline) {
        if p.RefreshModelSet(ctx) {
            ok = true
            break
        }
        time.Sleep(2 * time.Millisecond)
    }
    if !ok {
        t.Fatal("refresh must succeed after the key is fixed")
    }
    // A follow-up refresh must still reach upstream (state reset, not stuck).
    if !p.RefreshModelSet(ctx) {
        t.Fatal("refresh must keep succeeding after recovery")
    }
    if hits.Load() < 3 {
        t.Fatalf("expected upstream probed after recovery, hits=%d", hits.Load())
    }
}

// #1008: only auth failures back off. A 500 (or any non-auth error) keeps the
// historical behavior — every call reaches upstream and logs the plain WARN.
func TestRefreshModelSet_NonAuthErrorStillProbes(t *testing.T) {
    newCapturingLogger()
    defer slog.SetDefault(slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)))

    var hits atomic.Int64
    srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        if r.URL.Path == "/v1/models" {
            hits.Add(1)
            w.WriteHeader(http.StatusInternalServerError)
            return
        }
        w.WriteHeader(http.StatusInternalServerError)
    }))
    defer srv.Close()

    p := NewFusionMLXProvider(config.BackendConfig{Type: "fusion-mlx", BaseURL: srv.URL}, config.RoutingConfig{})
    ctx := context.Background()
    for i := 0; i < 5; i++ {
        if p.RefreshModelSet(ctx) {
            t.Fatal("refresh must fail on 500")
        }
    }
    if got := hits.Load(); got != 5 {
        t.Fatalf("non-auth errors must probe every call, hits=%d", got)
    }
}
