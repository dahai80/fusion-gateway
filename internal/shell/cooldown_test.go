package shell

import (
    "errors"
    "net"
    "net/http"
    "net/http/httptest"
    "net/url"
    "testing"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
)

// #896: deterministic per-upstream outlier ejection for the shell proxy
// plane. Streaks are per (upstream, class); ejection short-circuits the
// proxy before dialing; expiry restores dialing and the first success
// resets the counters.

func newTestCooldown(threshold int, window time.Duration) *UpstreamCooldown {
    return NewUpstreamCooldown(config.ShellUpstreamCooldownConfig{
        Enabled:          true,
        FailureThreshold: threshold,
        CooldownSeconds:  int(window.Seconds()),
    })
}

func TestUpstreamCooldown_EjectsAfterThresholdConsecutiveSameClass(t *testing.T) {
    cd := newTestCooldown(3, 60*time.Second)
    upstream := "http://127.0.0.1:1"
    for i := 0; i < 2; i++ {
        if ejected, _ := cd.Check(upstream); ejected {
            t.Fatalf("ejected before threshold at failure %d", i+1)
        }
        cd.RecordFailure(upstream, ClassConnectFail)
    }
    if ejected, _ := cd.Check(upstream); ejected {
        t.Fatal("ejected at threshold-1")
    }
    cd.RecordFailure(upstream, ClassConnectFail)
    ejected, retryAfter := cd.Check(upstream)
    if !ejected {
        t.Fatal("not ejected at threshold")
    }
    if retryAfter <= 0 || retryAfter > 60*time.Second {
        t.Fatalf("retry_after out of window: %v", retryAfter)
    }
}

func TestUpstreamCooldown_ClassChangeStartsNewStreak(t *testing.T) {
    cd := newTestCooldown(3, 60*time.Second)
    upstream := "http://127.0.0.1:2"
    cd.RecordFailure(upstream, ClassConnectFail)
    cd.RecordFailure(upstream, ClassConnectFail)
    cd.RecordFailure(upstream, ClassTimeout)
    if ejected, _ := cd.Check(upstream); ejected {
        t.Fatal("mixed-class failures must not eject")
    }
}

func TestUpstreamCooldown_SuccessResetsStreak(t *testing.T) {
    cd := newTestCooldown(3, 60*time.Second)
    upstream := "http://127.0.0.1:3"
    cd.RecordFailure(upstream, ClassServerError)
    cd.RecordFailure(upstream, ClassServerError)
    cd.RecordSuccess(upstream)
    cd.RecordFailure(upstream, ClassServerError)
    cd.RecordFailure(upstream, ClassServerError)
    if ejected, _ := cd.Check(upstream); ejected {
        t.Fatal("success must reset the streak")
    }
}

func TestUpstreamCooldown_SuccessAfterExpiryResetsAndLogs(t *testing.T) {
    cd := newTestCooldown(1, 1*time.Second)
    upstream := "http://127.0.0.1:4"
    cd.RecordFailure(upstream, ClassTimeout)
    if ejected, _ := cd.Check(upstream); !ejected {
        t.Fatal("threshold=1 must eject on first failure")
    }
    // Simulate window expiry without sleeping a full second of ejection
    // bookkeeping: force-expire via the internal clock seam.
    cd.expireAllForTest()
    if ejected, _ := cd.Check(upstream); ejected {
        t.Fatal("ejection must expire")
    }
    cd.RecordSuccess(upstream)
    cd.RecordFailure(upstream, ClassTimeout)
    if ejected, _ := cd.Check(upstream); !ejected {
        t.Fatal("post-expiry failure must start a fresh streak and eject again at threshold")
    }
}

func TestUpstreamCooldown_DisabledNeverEjects(t *testing.T) {
    cd := NewUpstreamCooldown(config.ShellUpstreamCooldownConfig{Enabled: false})
    upstream := "http://127.0.0.1:5"
    for i := 0; i < 10; i++ {
        cd.RecordFailure(upstream, ClassConnectFail)
    }
    if ejected, _ := cd.Check(upstream); ejected {
        t.Fatal("disabled cooldown must never eject")
    }
}

func TestUpstreamCooldown_PerUpstreamKeys(t *testing.T) {
    cd := newTestCooldown(2, 60*time.Second)
    cd.RecordFailure("http://127.0.0.1:6", ClassConnectFail)
    cd.RecordFailure("http://127.0.0.1:6", ClassConnectFail)
    if ejected, _ := cd.Check("http://127.0.0.1:7"); ejected {
        t.Fatal("sibling upstream must not be ejected")
    }
}

func TestClassifyTransportError(t *testing.T) {
    timeoutErr := &net.OpError{Op: "dial", Err: &timeoutError{}}
    if got := classifyTransportError(errors.New("connection refused")); got != ClassConnectFail {
        t.Fatalf("connection refused: want connect_fail, got %s", got)
    }
    if got := classifyTransportError(timeoutErr); got != ClassTimeout {
        t.Fatalf("timeout error: want timeout, got %s", got)
    }
    if got := classifyTransportError(errors.New("context deadline exceeded")); got != ClassTimeout {
        t.Fatalf("context deadline: want timeout, got %s", got)
    }
    if got := classifyTransportError(errors.New("EOF")); got != ClassConnectFail {
        t.Fatalf("generic transport error: want connect_fail, got %s", got)
    }
}

type timeoutError struct{}

func (*timeoutError) Error() string   { return "i/o timeout" }
func (*timeoutError) Timeout() bool   { return true }
func (*timeoutError) Temporary() bool { return true }

// End-to-end through the proxy plane: an always-5xx upstream ejects after
// the threshold and subsequent requests short-circuit without dialing.
func TestProxyUpstreamCooldown_ShortCircuitsEjectedUpstream(t *testing.T) {
    var hits int
    upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
        hits++
        w.WriteHeader(http.StatusBadGateway)
    }))
    defer upstream.Close()

    if _, err := url.Parse(upstream.URL); err != nil {
        t.Fatal(err)
    }
    registry := NewRegistry(nil, nil, 30*time.Second)
    m := validManifest("fusion-cool")
    m.Upstream = upstream.URL
    if err := registry.Upsert(m); err != nil {
        t.Fatalf("upsert: %v", err)
    }
    p := NewProxy(func(id string) (string, string) {
        u, k, _ := registry.UpstreamFor(id)
        return u, k
    })
    cd := newTestCooldown(2, 60*time.Second)
    p.SetUpstreamCooldown(cd)

    do := func() int {
        req := httptest.NewRequest(http.MethodGet, "/shell/fusion-cool/api/ping", nil)
        rec := httptest.NewRecorder()
        p.ServeHTTP(rec, req)
        return rec.Code
    }
    if code := do(); code != http.StatusBadGateway {
        t.Fatalf("first request must be forwarded, got %d", code)
    }
    if code := do(); code != http.StatusBadGateway {
        t.Fatalf("second request must be forwarded, got %d", code)
    }
    before := hits
    if code := do(); code != http.StatusServiceUnavailable {
        t.Fatalf("ejected upstream must short-circuit 503, got %d", code)
    }
    if hits != before {
        t.Fatal("ejected upstream must not be dialed")
    }
}
