package harness

import (
    "bufio"
    "context"
    "encoding/json"
    "errors"
    "net"
    "path/filepath"
    "os"
    "sync"
    "testing"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/taskidentity"
)

type testRPC struct {
    JSONRPC string         `json:"jsonrpc"`
    ID      int64          `json:"id,omitempty"`
    Method  string         `json:"method,omitempty"`
    Params  map[string]any `json:"params,omitempty"`
}

type testUDSPeer struct {
    listener net.Listener
    path     string
    calls    chan testRPC
    handler  func(testRPC) any
    done     chan struct{}
    mu       sync.Mutex
    conns    map[net.Conn]struct{}
    wg       sync.WaitGroup
}

func newTestUDSPeer(t *testing.T, handler func(testRPC) any) *testUDSPeer {
    t.Helper()
    dir, err := os.MkdirTemp("/tmp", "fg-harness-test-")
    if err != nil {
        t.Fatal(err)
    }
    t.Cleanup(func() { _ = os.RemoveAll(dir) })
    path := filepath.Join(dir, "h.sock")
    listener, err := net.Listen("unix", path)
    if err != nil {
        t.Fatal(err)
    }
    peer := startTestPeer(t, listener, path, handler)
    return peer
}

func listenUnix(path string) (net.Listener, error) {
    _ = os.Remove(path)
    return net.Listen("unix", path)
}

func startTestPeer(t *testing.T, listener net.Listener, path string, handler func(testRPC) any) *testUDSPeer {
    t.Helper()
    peer := &testUDSPeer{listener: listener, path: path, calls: make(chan testRPC, 16), handler: handler, done: make(chan struct{}), conns: make(map[net.Conn]struct{})}
    peer.wg.Add(1)
    go peer.serve()
    t.Cleanup(func() {
        close(peer.done)
        _ = listener.Close()
        peer.mu.Lock()
        for conn := range peer.conns {
            _ = conn.Close()
        }
        peer.mu.Unlock()
        peer.wg.Wait()
    })
    return peer
}

func (p *testUDSPeer) serve() {
    defer p.wg.Done()
    for {
        conn, err := p.listener.Accept()
        if err != nil {
            return
        }
        p.mu.Lock()
        p.conns[conn] = struct{}{}
        p.mu.Unlock()
        p.wg.Add(1)
        go p.serveConn(conn)
    }
}

func (p *testUDSPeer) serveConn(conn net.Conn) {
    defer p.wg.Done()
    defer func() {
        _ = conn.Close()
        p.mu.Lock()
        delete(p.conns, conn)
        p.mu.Unlock()
    }()
    scanner := bufio.NewScanner(conn)
    writer := bufio.NewWriter(conn)
    for scanner.Scan() {
        var call testRPC
        if json.Unmarshal(scanner.Bytes(), &call) != nil {
            return
        }
        select {
        case p.calls <- call:
        case <-p.done:
            return
        }
        if call.Method == "hello" {
            _ = json.NewEncoder(writer).Encode(map[string]any{"jsonrpc": "2.0", "id": call.ID, "ok": true, "protocol": "fusion-telemetry", "version": "1.0", "capabilities": []string{"post_llm", "pre_llm"}})
            _ = writer.Flush()
            continue
        }
        result := p.handler(call)
        if result != nil {
            _ = json.NewEncoder(writer).Encode(map[string]any{"jsonrpc": "2.0", "id": call.ID, "ok": true, "verdict": result})
            _ = writer.Flush()
        }
    }
}

func TestPreLLMHelloProtocolAndPolicyVerdict(t *testing.T) {
    peer := newTestUDSPeer(t, func(call testRPC) any {
        if call.Method != "pre_llm" {
            t.Errorf("unexpected method %q", call.Method)
        }
        if call.Params["budget_tokens"] != float64(8) || call.Params["raw_tokens"] != float64(12) || call.Params["cache_miss_ratio"] != 0.25 {
            t.Errorf("policy fields not propagated: %#v", call.Params)
        }
        return "pass"
    })
    gate := NewGate(GateConfig{SocketPath: peer.path, Timeout: 50 * time.Millisecond})
    decision, err := gate.Check(context.Background(), PreLLMRequest{
        RequestID: "request-1", TraceID: "trace-1", Model: "test-model",
        BudgetTokens: 8, RawTokens: 12, CacheMissRatio: 0.25,
        Messages: []Message{{Role: "user", Content: "prompt"}},
    })
    if err != nil || !decision.Proceed {
        t.Fatalf("policy pass rejected: decision=%#v err=%v", decision, err)
    }
    hello := <-peer.calls
    if hello.Method != "hello" || hello.Params["protocol"] != "fusion-telemetry" || hello.Params["version"] != "1.0" {
        t.Fatalf("invalid telemetry hello: %#v", hello)
    }
}

func TestPreLLMTelemetryPolicyBlock(t *testing.T) {
    peer := newTestUDSPeer(t, func(call testRPC) any {
        return "block"
    })
    gate := NewGate(GateConfig{SocketPath: peer.path, Timeout: 50 * time.Millisecond})
    deadline := time.Now().Add(2 * time.Second)
    for {
        _, err := gate.Check(context.Background(), PreLLMRequest{BudgetTokens: 99, RawTokens: 12})
        var denied *BudgetDeniedError
        if errors.As(err, &denied) && denied.Code == "L3_GLOBAL_BUDGET_EXHAUSTED" {
            return
        }
        if err != nil || time.Now().After(deadline) {
            t.Fatalf("telemetry block did not become budget denial: %v", err)
        }
    }
}

func TestPreLLMHardTimeoutRiskPolicy(t *testing.T) {
    peer := newTestUDSPeer(t, func(call testRPC) any {
        time.Sleep(200 * time.Millisecond)
        return "pass"
    })
    gate := NewGate(GateConfig{SocketPath: peer.path, Timeout: 50 * time.Millisecond})
    start := time.Now()
    _, err := gate.Check(context.Background(), PreLLMRequest{HighRisk: true, Model: "test-model"})
    if !errors.Is(err, ErrFailClosed) {
        t.Fatalf("high-risk timeout must fail closed, got %v", err)
    }
    if elapsed := time.Since(start); elapsed > 120*time.Millisecond {
        t.Fatalf("50ms deadline exceeded: %s", elapsed)
    }
    decision, err := gate.Check(context.Background(), PreLLMRequest{Model: "test-model"})
    if err != nil || !decision.Proceed {
        t.Fatalf("low-risk timeout must fail open: decision=%#v err=%v", decision, err)
    }
}

func TestPreLLMBudgetDenied(t *testing.T) {
    peer := newTestUDSPeer(t, func(call testRPC) any {
        return "block"
    })
    gate := NewGate(GateConfig{SocketPath: peer.path, Timeout: 50 * time.Millisecond})
    _, err := gate.Check(context.Background(), PreLLMRequest{Model: "test-model"})
    var denied *BudgetDeniedError
    if !errors.As(err, &denied) || denied.Code != "L3_GLOBAL_BUDGET_EXHAUSTED" {
        t.Fatalf("expected budget denial, got %v", err)
    }
}

func TestPreLLMCancellation(t *testing.T) {
    started := make(chan struct{})
    peer := newTestUDSPeer(t, func(call testRPC) any {
        close(started)
        time.Sleep(time.Second)
        return "pass"
    })
    gate := NewGate(GateConfig{SocketPath: peer.path, Timeout: 50 * time.Millisecond})
    ctx, cancel := context.WithCancel(context.Background())
    go func() {
        <-started
        cancel()
    }()
    _, err := gate.Check(ctx, PreLLMRequest{HighRisk: true})
    if !errors.Is(err, context.Canceled) {
        t.Fatalf("expected request cancellation, got %v", err)
    }
}

func TestFP002LocalReservationsTrackOverlappingDeliveriesWithSameRequestID(t *testing.T) {
    peer := newTestUDSPeer(t, func(call testRPC) any {
        if call.Params["request_id"] != "same-id" || call.Params["reservation_id"] != nil {
            t.Errorf("private reservation changed the legacy wire request: %+v", call.Params)
        }
        return "pass"
    })
    gate := NewGate(GateConfig{SocketPath: peer.path, LocalBudgetTokens: 10})
    t.Cleanup(func() { _ = gate.Close() })
    identity := &taskidentity.Identity{Schema: taskidentity.Schema, TaskID: "task-1", WorkItemID: "work-1"}
    req := PreLLMRequest{RequestID: "same-id", TenantID: "org", TaskIdentity: identity, BudgetTokens: 4}
    for _, reservationID := range []string{"delivery-1", "delivery-2"} {
        req.LocalReservationID = reservationID
        if decision, err := gate.Check(t.Context(), req); err != nil || !decision.Proceed {
            t.Fatalf("both deliveries fit under the budget: %+v %v", decision, err)
        }
    }
    gate.RecordUsage(Usage{RequestID: "same-id", LocalReservationID: "delivery-2", TenantID: "org", TaskIdentity: identity, MeteredTokens: 1})
    gate.RecordUsage(Usage{RequestID: "same-id", LocalReservationID: "delivery-1", TenantID: "org", TaskIdentity: identity})
    req.LocalReservationID = "delivery-3"
    req.BudgetTokens = 9
    if decision, err := gate.Check(t.Context(), req); err != nil || !decision.Proceed {
        t.Fatalf("released deliveries still consume local capacity: %+v %v", decision, err)
    }
}

func TestFP002SessionDoesNotShareTaskPolicyApproval(t *testing.T) {
    peer := newTestUDSPeer(t, func(call testRPC) any {
        if call.Params["request_id"] == "request-1" {
            return "pass"
        }
        return "block"
    })
    gate := NewGate(GateConfig{SocketPath: peer.path, Timeout: 50*time.Millisecond})
    t.Cleanup(func() { _ = gate.Close() })
    req := PreLLMRequest{RequestID: "request-1", TenantID: "org", SessionID: "session", HighRisk: true, BudgetTokens: 1,
        TaskIdentity: &taskidentity.Identity{Schema: taskidentity.Schema, TaskID: "task-1", WorkItemID: "work-1"},
    }
    if decision, err := gate.Check(context.Background(), req); err != nil || !decision.Proceed {
        t.Fatalf("first task should pass: %+v %v", decision, err)
    }
    req.RequestID = "request-2"
    req.TaskIdentity = &taskidentity.Identity{Schema: taskidentity.Schema, TaskID: "task-2", WorkItemID: "work-2"}
    if decision, err := gate.Check(context.Background(), req); err == nil || decision.Proceed {
        t.Fatalf("second task reused approval from the first: %+v %v", decision, err)
    }
}
