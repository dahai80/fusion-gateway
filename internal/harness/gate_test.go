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
            _ = json.NewEncoder(writer).Encode(map[string]any{"jsonrpc": "2.0", "id": call.ID, "result": map[string]any{"protocol_version": 1}})
            _ = writer.Flush()
            continue
        }
        result := p.handler(call)
        if result != nil {
            _ = json.NewEncoder(writer).Encode(map[string]any{"jsonrpc": "2.0", "id": call.ID, "result": result})
            _ = writer.Flush()
        }
    }
}

func TestPreLLMHelloProtocolAndCompaction(t *testing.T) {
    peer := newTestUDSPeer(t, func(call testRPC) any {
        if call.Method != "pre_llm" {
            t.Errorf("unexpected method %q", call.Method)
        }
        if call.Params["request_id"] != "request-1" || call.Params["trace_id"] != "trace-1" {
            t.Errorf("request/trace not propagated: %#v", call.Params)
        }
        return map[string]any{
            "proceed": true,
            "reason": "",
            "messages": []any{map[string]any{"role": "user", "content": "compact"}},
            "spent_tokens": 4,
            "limit_tokens": 10,
        }
    })
    gate := NewGate(GateConfig{SocketPath: peer.path, Timeout: 50 * time.Millisecond})
    decision, err := gate.Check(context.Background(), PreLLMRequest{
        RequestID: "request-1", TraceID: "trace-1", Model: "test-model",
        Messages: []Message{{Role: "user", Content: "long original prompt"}},
    })
    if err != nil {
        t.Fatal(err)
    }
    if !decision.Proceed || len(decision.Messages) != 1 || decision.Messages[0].Content != "compact" {
        t.Fatalf("compaction not applied: %#v", decision)
    }
    hello := <-peer.calls
    if hello.Method != "hello" || hello.Params["protocol_version"] != float64(1) {
        t.Fatalf("invalid hello: %#v", hello)
    }
}

func TestPreLLMHardTimeoutRiskPolicy(t *testing.T) {
    peer := newTestUDSPeer(t, func(call testRPC) any {
        time.Sleep(200 * time.Millisecond)
        return map[string]any{"proceed": true}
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
        return map[string]any{"proceed": false, "reason": "budget exhausted", "spent_tokens": 11, "limit_tokens": 10}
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
        return map[string]any{"proceed": true}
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
