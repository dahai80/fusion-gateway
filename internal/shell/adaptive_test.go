package shell

import (
    "net/http"
    "net/http/httptest"
    "net/url"
    "testing"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
)

// #908: adaptive per-upstream concurrency (Gradient2 lineage). Deterministic
// given the same request/RTT sequence: one mutex, one PRNG-free computation.

func TestAdaptiveLimitRejectsWhenInflightReachesLimit(t *testing.T) {
    a := NewAdaptiveLimit(config.ShellAdaptiveConfig{Enabled: true, Floor: 1, Ceiling: 2})
    if ok, _ := a.Acquire("u"); !ok {
        t.Fatal("first acquire rejected before limit reached")
    }
    if ok, _ := a.Acquire("u"); !ok {
        t.Fatal("second acquire rejected before limit reached")
    }
    ok, retryAfter := a.Acquire("u")
    if ok {
        t.Fatal("acquire allowed past limit")
    }
    if retryAfter <= 0 {
        t.Fatal("rejection must carry a positive Retry-After")
    }
    a.Release("u", 10*time.Millisecond)
    if ok, _ := a.Acquire("u"); !ok {
        t.Fatal("acquire rejected after release freed a slot")
    }
}

func TestAdaptiveLimitShrinksUnderLatencyGrowth(t *testing.T) {
    a := NewAdaptiveLimit(config.ShellAdaptiveConfig{Enabled: true, Floor: 2, Ceiling: 100})
    // Warm with flat latency: no queueing trend, limit must hold at ceiling.
    for i := 0; i < 5; i++ {
        a.Acquire("u")
        a.Release("u", 10*time.Millisecond)
    }
    if got := a.EffectiveLimit("u"); got != 100 {
        t.Fatalf("flat latency changed limit: got %d want 100", got)
    }
    // Sustained growth: fast EWMA outruns slow EWMA, limit shrinks.
    prev := a.EffectiveLimit("u")
    shrunk := false
    for _, ms := range []int{20, 40, 80, 160, 320} {
        a.Acquire("u")
        a.Release("u", time.Duration(ms)*time.Millisecond)
        got := a.EffectiveLimit("u")
        if got > prev {
            t.Fatalf("limit grew under latency growth: %d -> %d", prev, got)
        }
        if got < prev {
            shrunk = true
        }
        prev = got
    }
    if !shrunk {
        t.Fatal("limit never shrank under sustained latency growth")
    }
    if got := a.EffectiveLimit("u"); got < 2 {
        t.Fatalf("limit broke floor: %d < 2", got)
    }
}

func TestAdaptiveLimitRecoversAfterLatencyStabilizes(t *testing.T) {
    a := NewAdaptiveLimit(config.ShellAdaptiveConfig{Enabled: true, Floor: 1, Ceiling: 50})
    for i := 0; i < 8; i++ {
        a.Acquire("u")
        a.Release("u", time.Duration(10<<i)*time.Millisecond)
    }
    low := a.EffectiveLimit("u")
    // Latency flatlines at the high level: fast converges to slow, no
    // queueing trend, limit grows back toward the ceiling additively.
    for i := 0; i < 60; i++ {
        a.Acquire("u")
        a.Release("u", 2560*time.Millisecond)
    }
    if got := a.EffectiveLimit("u"); got <= low {
        t.Fatalf("limit did not recover: start %d now %d", low, got)
    }
    if got := a.EffectiveLimit("u"); got > 50 {
        t.Fatalf("limit broke ceiling: %d > 50", got)
    }
}

func TestAdaptiveLimitDisabledAlwaysAllows(t *testing.T) {
    a := NewAdaptiveLimit(config.ShellAdaptiveConfig{Enabled: false, Floor: 1, Ceiling: 1})
    for i := 0; i < 5; i++ {
        if ok, _ := a.Acquire("u"); !ok {
            t.Fatalf("acquire %d rejected while disabled", i)
        }
    }
}

func TestAdaptiveLimitDeterministicTrajectory(t *testing.T) {
    run := func() []int {
        a := NewAdaptiveLimit(config.ShellAdaptiveConfig{Enabled: true, Floor: 2, Ceiling: 64})
        rtts := []time.Duration{5, 5, 10, 20, 40, 40, 80, 160, 20, 10, 10, 5}
        var traj []int
        for _, d := range rtts {
            a.Acquire("u")
            a.Release("u", d)
            traj = append(traj, a.EffectiveLimit("u"))
        }
        return traj
    }
    t1, t2 := run(), run()
    if len(t1) != len(t2) {
        t.Fatalf("trajectory length mismatch: %d vs %d", len(t1), len(t2))
    }
    for i := range t1 {
        if t1[i] != t2[i] {
            t.Fatalf("trajectory diverged at %d: %v vs %v", i, t1, t2)
        }
    }
}

func TestProxyAdaptiveLimit_ShortCircuitsSaturatedUpstream(t *testing.T) {
    var hits int
    upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
        hits++
        w.WriteHeader(http.StatusOK)
    }))
    defer upstream.Close()

    if _, err := url.Parse(upstream.URL); err != nil {
        t.Fatal(err)
    }
    registry := NewRegistry(nil, nil, 30*time.Second)
    m := validManifest("fusion-sat")
    m.Upstream = upstream.URL
    if err := registry.Upsert(m); err != nil {
        t.Fatalf("upsert: %v", err)
    }
    p := NewProxy(func(id string) (string, string) {
        u, k, _ := registry.UpstreamFor(id)
        return u, k
    })
    lim := NewAdaptiveLimit(config.ShellAdaptiveConfig{
        Enabled: true, Floor: 1, Ceiling: 1,
    })
    p.SetAdaptiveLimit(lim)

    do := func() int {
        req := httptest.NewRequest(http.MethodGet, "/shell/fusion-sat/api/ping", nil)
        rec := httptest.NewRecorder()
        p.ServeHTTP(rec, req)
        return rec.Code
    }
    if code := do(); code != http.StatusOK {
        t.Fatalf("first request must be forwarded, got %d", code)
    }
    // Hold the only slot: the upstream is now saturated from the proxy's
    // point of view, so the next request must short-circuit without dialing.
    if ok, retry := lim.Acquire(upstream.URL); !ok || retry != 0 {
        t.Fatalf("expected to hold the single slot (ok=%v retry=%v)", ok, retry)
    }
    before := hits
    if code := do(); code != http.StatusServiceUnavailable {
        t.Fatalf("saturated upstream must short-circuit 503, got %d", code)
    }
    if hits != before {
        t.Fatal("saturated upstream must not be dialed while at limit")
    }
    lim.Release(upstream.URL, 5*time.Millisecond)
    if code := do(); code != http.StatusOK {
        t.Fatalf("request after slot release must be forwarded, got %d", code)
    }
}
