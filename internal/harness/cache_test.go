package harness

import (
    "context"
    "errors"
    "sync/atomic"
    "testing"
    "time"
)

func TestLocalBudgetReservesWithoutUDSAndReconciles(t *testing.T) {
    var calls atomic.Int64
    peer := newTestUDSPeer(t, func(call testRPC) any {
        calls.Add(1)
        return map[string]any{"proceed": true, "spent_tokens": 0, "limit_tokens": 10}
    })
    gate := NewGate(GateConfig{SocketPath: peer.path, Timeout: 50 * time.Millisecond, CacheEntries: 8})
    for i := 0; i < 2; i++ {
        decision, err := gate.Check(context.Background(), PreLLMRequest{Model: "test-model", SessionID: "one", BudgetTokens: 4})
        if err != nil || !decision.Proceed {
            t.Fatalf("cached reservation %d failed: %#v %v", i, decision, err)
        }
    }
    if got := calls.Load(); got != 1 {
        t.Fatalf("local bucket must avoid repeated UDS calls, got %d", got)
    }
    _, err := gate.Check(context.Background(), PreLLMRequest{Model: "test-model", SessionID: "one", BudgetTokens: 4})
    var denied *BudgetDeniedError
    if !errors.As(err, &denied) {
        t.Fatalf("local token bucket must reject over-limit reservation, got %v", err)
    }
    gate.RecordUsage(Usage{SessionID: "one", MeteredTokens: 7})
    decision, err := gate.Check(context.Background(), PreLLMRequest{Model: "test-model", SessionID: "one", BudgetTokens: 3})
    if err != nil || !decision.Proceed {
        t.Fatalf("usage reconciliation must release unused reservation: %#v %v", decision, err)
    }
}

func TestLocalBudgetAuthoritativeSpentDoesNotDoubleCountUsage(t *testing.T) {
    peer := newTestUDSPeer(t, func(call testRPC) any {
        return map[string]any{"proceed": true, "spent_tokens": 4, "limit_tokens": 10}
    })
    gate := NewGate(GateConfig{SocketPath: peer.path, Timeout: 50 * time.Millisecond, CacheEntries: 8})
    req := PreLLMRequest{RequestID: "request-1", Model: "test-model", SessionID: "one", BudgetTokens: 4}
    if _, err := gate.Check(context.Background(), req); err != nil {
        t.Fatal(err)
    }
    gate.RecordUsage(Usage{RequestID: "request-1", SessionID: "one", MeteredTokens: 4})
    decision, err := gate.Check(context.Background(), PreLLMRequest{RequestID: "request-2", Model: "test-model", SessionID: "one", BudgetTokens: 3})
    if err != nil || !decision.Proceed {
        t.Fatalf("authoritative spent and actual usage were double-counted: %#v %v", decision, err)
    }
}

func TestLocalBudgetCacheIsBounded(t *testing.T) {
    peer := newTestUDSPeer(t, func(call testRPC) any {
        return map[string]any{"proceed": true, "spent_tokens": 0, "limit_tokens": 100}
    })
    gate := NewGate(GateConfig{SocketPath: peer.path, Timeout: 50 * time.Millisecond, CacheEntries: 2})
    for _, session := range []string{"one", "two", "three"} {
        if _, err := gate.Check(context.Background(), PreLLMRequest{SessionID: session, BudgetTokens: 1}); err != nil {
            t.Fatal(err)
        }
    }
    if got := gate.CacheLen(); got > 2 {
        t.Fatalf("cache exceeds configured bound: %d", got)
    }
}

func TestPreLLMReconnectsAfterPeerRestart(t *testing.T) {
    first := newTestUDSPeer(t, func(call testRPC) any {
        return map[string]any{"proceed": true}
    })
    gate := NewGate(GateConfig{SocketPath: first.path, Timeout: 50 * time.Millisecond})
    if _, err := gate.Check(context.Background(), PreLLMRequest{Model: "test-model"}); err != nil {
        t.Fatal(err)
    }
    if err := first.listener.Close(); err != nil {
        t.Fatal(err)
    }
    if err := gate.Close(); err != nil {
        t.Fatal(err)
    }
    second := newTestUDSPeerAt(t, first.path, func(call testRPC) any {
        return map[string]any{"proceed": true, "spent_tokens": 0, "limit_tokens": 100}
    })
    if _, err := gate.Check(context.Background(), PreLLMRequest{Model: "test-model"}); err != nil {
        t.Fatalf("reconnect failed: %v", err)
    }
    for i := 0; i < 2; i++ {
        <-second.calls
    }
}

func newTestUDSPeerAt(t *testing.T, path string, handler func(testRPC) any) *testUDSPeer {
    t.Helper()
    listener, err := listenUnix(path)
    if err != nil {
        t.Fatal(err)
    }
    return startTestPeer(t, listener, path, handler)
}
