package harness

import (
    "context"
    "errors"
    "fmt"
    "sync/atomic"
    "testing"
    "time"
)

func TestLocalBudgetReconcilesOutOfOrderUsagePerRequest(t *testing.T) {
    var calls atomic.Int64
    peer := newTestUDSPeer(t, func(call testRPC) any {
        calls.Add(1)
        return map[string]any{"proceed": true, "spent_tokens": 0, "limit_tokens": 10}
    })
    gate := NewGate(GateConfig{SocketPath: peer.path, Timeout: 50 * time.Millisecond})
    for _, requestID := range []string{"one", "two"} {
        if _, err := gate.Check(context.Background(), PreLLMRequest{RequestID: requestID, SessionID: "shared", BudgetTokens: 4}); err != nil {
            t.Fatal(err)
        }
    }
    gate.RecordUsage(Usage{RequestID: "one", SessionID: "shared", MeteredTokens: 4})
    gate.RecordUsage(Usage{RequestID: "two", SessionID: "shared", MeteredTokens: 2})
    if _, err := gate.Check(context.Background(), PreLLMRequest{RequestID: "three", SessionID: "shared", BudgetTokens: 4}); err != nil {
        t.Fatalf("out-of-order reconciliation overcounted actual spend: %v", err)
    }
    gate.RecordUsage(Usage{RequestID: "three", SessionID: "shared", MeteredTokens: 3})
    if _, err := gate.Check(context.Background(), PreLLMRequest{RequestID: "four", SessionID: "shared", BudgetTokens: 1}); err != nil {
        t.Fatalf("exact-limit reservation denied: %v", err)
    }
    gate.RecordUsage(Usage{RequestID: "four", SessionID: "shared", MeteredTokens: 1})
    if _, err := gate.Check(context.Background(), PreLLMRequest{RequestID: "five", SessionID: "shared", BudgetTokens: 1}); err == nil {
        t.Fatal("over-limit reservation unexpectedly allowed")
    }
}

func TestLocalBudgetConcurrentChecksPreserveReservations(t *testing.T) {
    gate := NewGate(GateConfig{})
    key := budgetKey(PreLLMRequest{SessionID: "shared"})
    gate.buckets[key] = &budgetBucket{key: key, limit: 10}
    gate.mu.Lock()
    first, _, _ := gate.reserveLocked(PreLLMRequest{RequestID: "one", SessionID: "shared", BudgetTokens: 8})
    if first == nil {
        gate.mu.Unlock()
        t.Fatal("missing first reservation")
    }
    gate.cacheDecisionLocked(PreLLMRequest{RequestID: "two", SessionID: "shared", BudgetTokens: 2}, PreLLMDecision{Proceed: true, LimitTokens: 10})
    reserved := gate.buckets[key].reserved
    gate.mu.Unlock()
    if reserved != 10 {
        t.Fatalf("concurrent pre-check erased first reservation: reserved=%d", reserved)
    }
}

func TestLocalBudgetUnknownUsageDoesNotReleaseReservations(t *testing.T) {
    peer := newTestUDSPeer(t, func(call testRPC) any {
        return map[string]any{"proceed": true, "spent_tokens": 0, "limit_tokens": 10}
    })
    gate := NewGate(GateConfig{SocketPath: peer.path, Timeout: 50 * time.Millisecond})
    if _, err := gate.Check(context.Background(), PreLLMRequest{RequestID: "one", SessionID: "shared", BudgetTokens: 8}); err != nil {
        t.Fatal(err)
    }
    gate.RecordUsage(Usage{RequestID: "missing", SessionID: "shared", MeteredTokens: 0})
    if _, err := gate.Check(context.Background(), PreLLMRequest{RequestID: "two", SessionID: "shared", BudgetTokens: 3}); err == nil {
        t.Fatal("unknown usage released another request reservation")
    }
}

func TestLocalBudgetSeparatesTenantScope(t *testing.T) {
    var calls atomic.Int64
    peer := newTestUDSPeer(t, func(call testRPC) any {
        calls.Add(1)
        return map[string]any{"proceed": true, "spent_tokens": 0, "limit_tokens": 10}
    })
    gate := NewGate(GateConfig{SocketPath: peer.path, Timeout: 50 * time.Millisecond})
    for i, tenant := range []string{"tenant-a", "tenant-b"} {
        if _, err := gate.Check(context.Background(), PreLLMRequest{RequestID: fmt.Sprintf("request-%d", i), TenantID: tenant, SessionID: "shared", BudgetTokens: 8}); err != nil {
            t.Fatal(err)
        }
    }
    if got := calls.Load(); got != 2 {
        t.Fatalf("tenant cache collision skipped upstream verdict: %d", got)
    }
    gate.RecordUsage(Usage{RequestID: "request-0", TenantID: "tenant-a", SessionID: "shared", MeteredTokens: 8})
    gate.RecordUsage(Usage{RequestID: "request-1", TenantID: "tenant-b", SessionID: "shared", MeteredTokens: 0})
    _, err := gate.Check(context.Background(), PreLLMRequest{TenantID: "tenant-b", SessionID: "shared", BudgetTokens: 3})
    if err != nil {
        t.Fatalf("tenant-a usage changed tenant-b bucket: %v", err)
    }
    _, err = gate.Check(context.Background(), PreLLMRequest{RequestID: "tenant-a-next", TenantID: "tenant-a", SessionID: "shared", BudgetTokens: 3})
    var denied *BudgetDeniedError
    if !errors.As(err, &denied) {
        t.Fatalf("tenant-a exhausted bucket did not deny: %v", err)
    }
}
