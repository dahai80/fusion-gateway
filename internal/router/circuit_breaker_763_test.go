package router

import (
    "testing"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
)

func newTestBreakerFor763(t *testing.T) *CircuitBreaker {
    t.Helper()
    return NewCircuitBreaker(config.CircuitBreakerConfig{
        FailureThreshold: 1,
        Timeout:          10 * time.Millisecond,
        SuccessThreshold: 3,
    })
}

// #763: the first forwarded chunk of the admitted probe closes the half-open
// breaker immediately — a minutes-long streaming generation must not starve
// recovery while the backend is demonstrably serving.
func Test763_RecordProbeFirstByte_ClosesHalfOpen(t *testing.T) {
    cb := newTestBreakerFor763(t)
    cb.RecordFailure() // trips open
    if cb.State() != StateOpen {
        t.Fatalf("expected open after failure, got %s", cb.State())
    }
    time.Sleep(15 * time.Millisecond) // past Timeout
    if cb.Admit() {
        t.Fatalf("first Admit after timeout only transitions open->half_open and denies")
    }
    if !cb.Admit() {
        t.Fatalf("expected probe admission in half-open")
    }
    if cb.State() != StateHalfOpen {
        t.Fatalf("expected half_open, got %s", cb.State())
    }

    cb.RecordProbeFirstByte()
    if cb.State() != StateClosed {
        t.Fatalf("probe first byte must close the breaker, got %s", cb.State())
    }
    if cb.probeInFlight {
        t.Fatalf("probe reservation must be cleared")
    }
    // second caller admitted immediately (no starvation)
    if !cb.Admit() {
        t.Fatalf("closed breaker must admit callers")
    }
}

// #763: no-op when not half-open or no probe in flight — a stray first-byte
// notification must not manufacture state transitions.
func Test763_RecordProbeFirstByte_NoopCases(t *testing.T) {
    cb := newTestBreakerFor763(t)
    cb.RecordProbeFirstByte() // closed, no probe
    if cb.State() != StateClosed {
        t.Fatalf("closed state must be untouched, got %s", cb.State())
    }

    cb.RecordFailure()
    time.Sleep(15 * time.Millisecond)
    _ = cb.Admit() // open->half_open transition call
    if !cb.Admit() {
        t.Fatalf("expected probe admission")
    }
    cb.probeInFlight = false // probe diverted post-admission (#568 shape)
    cb.RecordProbeFirstByte()
    if cb.State() != StateHalfOpen {
        t.Fatalf("half_open without probe must be untouched, got %s", cb.State())
    }
}
