package harness

import (
    "context"
    "errors"
    "sync"
    "testing"
    "time"
)

func TestPreLLMHardDeadlineIncludesQueuedCallers(t *testing.T) {
    peer := newTestUDSPeer(t, func(call testRPC) any {
        time.Sleep(200 * time.Millisecond)
        return map[string]any{"proceed": true}
    })
    gate := NewGate(GateConfig{SocketPath: peer.path, Timeout: 50 * time.Millisecond})
    start := time.Now()
    const callers = 4
    var wg sync.WaitGroup
    wg.Add(callers)
    errorsCh := make(chan error, callers)
    for i := 0; i < callers; i++ {
        go func() {
            defer wg.Done()
            _, err := gate.Check(context.Background(), PreLLMRequest{HighRisk: true})
            errorsCh <- err
        }()
    }
    wg.Wait()
    close(errorsCh)
    if elapsed := time.Since(start); elapsed > 150*time.Millisecond {
        t.Fatalf("queued pre_llm calls exceeded 50ms hard deadline: %s", elapsed)
    }
    for err := range errorsCh {
        if !errors.Is(err, ErrFailClosed) {
            t.Fatalf("queued caller did not fail closed: %v", err)
        }
    }
}

func TestPreLLMCancelWhileQueuedReturnsContextCanceled(t *testing.T) {
    started := make(chan struct{})
    peer := newTestUDSPeer(t, func(call testRPC) any {
        select {
        case <-started:
        default:
            close(started)
        }
        time.Sleep(200 * time.Millisecond)
        return map[string]any{"proceed": true}
    })
    gate := NewGate(GateConfig{SocketPath: peer.path, Timeout: 50 * time.Millisecond})
    firstDone := make(chan struct{})
    go func() {
        defer close(firstDone)
        _, _ = gate.Check(context.Background(), PreLLMRequest{HighRisk: true})
    }()
    <-started
    ctx, cancel := context.WithCancel(context.Background())
    cancel()
    _, err := gate.Check(ctx, PreLLMRequest{HighRisk: true})
    if !errors.Is(err, context.Canceled) {
        t.Fatalf("queued parent cancellation must return context.Canceled, got %v", err)
    }
    <-firstDone
}
