package harness

import (
    "bufio"
    "context"
    "encoding/json"
    "net"
    "os"
    "path/filepath"
    "sync"
    "testing"
    "time"
)

func testEvent(id string) PostLLMEvent {
    return PostLLMEvent{RequestID: id, Provider: "fusion-mlx", Model: "test-model", MeteredTokens: 7, RawTokens: 9, CachedTokens: 2, GenerationDurationMS: 12, TraceContext: TraceContext{WorkItemID: "work-1", DispatchID: "dispatch-1", BrainMode: "plan", AgentName: "agent-1"}}
}

func TestWALPersistsBeforeOrderedReplay(t *testing.T) {
    dir := t.TempDir()
    socketPath := shortSocketPath(t)
    cfg := SpoolConfig{SocketPath: socketPath, Dir: dir, MaxQueue: 4, MaxRecords: 4, MaxBytes: 1 << 20, BatchSize: 2, RetryBackoff: time.Millisecond, MaxRetries: 2}
    spool, err := NewSpool(cfg)
    if err != nil {
        t.Fatal(err)
    }
    if !spool.Enqueue(testEvent("r1")) || !spool.Enqueue(testEvent("r2")) {
        t.Fatal("events rejected from empty queue")
    }
    if err := spool.Flush(context.Background()); err == nil {
        t.Fatal("dead peer must leave durable events pending")
    }
    spool.Close()
    if got := spool.Pending(); got != 2 {
        t.Fatalf("events were not retained after dead peer: %d", got)
    }
    received := make(chan PostLLMEvent, 2)
    listener := startAckPostPeer(t, cfg.SocketPath, received)
    defer listener.Close()
    restarted, err := NewSpool(cfg)
    if err != nil {
        t.Fatal(err)
    }
    defer restarted.Close()
    if err := restarted.Flush(context.Background()); err != nil {
        t.Fatal(err)
    }
    for _, want := range []string{"r1", "r2"} {
        select {
        case event := <-received:
            if event.RequestID != want || event.MeteredTokens != 7 || event.TraceContext.WorkItemID != "work-1" {
                t.Fatalf("out of order or invalid event: %#v", event)
            }
        case <-time.After(time.Second):
            t.Fatal("timed out waiting for replay")
        }
    }
    if restarted.Pending() != 0 {
        t.Fatal("acknowledged events still pending")
    }
}

func TestSpoolEnqueueNeverBlocksAndBoundsQueue(t *testing.T) {
    cfg := SpoolConfig{Dir: t.TempDir(), SocketPath: filepath.Join(t.TempDir(), "dead.sock"), MaxQueue: 1, MaxRecords: 10, MaxBytes: 1 << 20, BatchSize: 1}
    spool, err := NewSpool(cfg)
    if err != nil {
        t.Fatal(err)
    }
    defer spool.Close()
    if !spool.Enqueue(testEvent("r1")) {
        t.Fatal("first event rejected")
    }
    start := time.Now()
    if spool.Enqueue(testEvent("r2")) {
        t.Fatal("full queue must reject instead of blocking")
    }
    if time.Since(start) > 20*time.Millisecond {
        t.Fatal("full queue blocked response path")
    }
    if spool.Dropped() != 1 {
        t.Fatal("queue overflow was not counted")
    }
}

func TestWALTruncatedTailAndCorruptionRecovery(t *testing.T) {
    for _, truncated := range []bool{true, false} {
        t.Run(map[bool]string{true: "truncated", false: "corrupt"}[truncated], func(t *testing.T) {
            dir := t.TempDir()
            path := filepath.Join(dir, walFileName)
            valid, err := marshalWALRecord(walRecord{Event: testEvent("good")})
            if err != nil {
                t.Fatal(err)
            }
            damaged := append([]byte{}, valid...)
            if truncated {
                damaged = damaged[:len(damaged)-3]
            } else {
                damaged[len(damaged)-1] ^= 0xff
            }
            if err := os.WriteFile(path, append(valid, damaged...), 0o600); err != nil {
                t.Fatal(err)
            }
            spool, err := NewSpool(SpoolConfig{Dir: dir, SocketPath: filepath.Join(dir, "dead.sock"), MaxQueue: 2, MaxRecords: 4, MaxBytes: 1 << 20})
            if err != nil {
                t.Fatal(err)
            }
            defer spool.Close()
            if spool.Pending() != 1 {
                t.Fatalf("valid prefix was not recovered: %d", spool.Pending())
            }
            matches, err := filepath.Glob(filepath.Join(dir, "*.corrupt-*"))
            if err != nil || len(matches) != 1 {
                t.Fatalf("corrupt suffix not quarantined: %v %#v", err, matches)
            }
        })
    }
}

func TestSpoolGracefulShutdownFlushesQueue(t *testing.T) {
    dir := t.TempDir()
    socketPath := shortSocketPath(t)
    received := make(chan PostLLMEvent, 1)
    listener := startNotificationPeer(t, socketPath, received)
    defer listener.Close()
    spool, err := NewSpool(SpoolConfig{Dir: dir, SocketPath: socketPath, MaxQueue: 2, MaxRecords: 2, MaxBytes: 1 << 20, BatchSize: 1, RetryBackoff: time.Millisecond})
    if err != nil {
        t.Fatal(err)
    }
    spool.Start(context.Background())
    if !spool.Enqueue(testEvent("r1")) {
        t.Fatal("enqueue failed")
    }
    done := make(chan struct{})
    go func() {
        spool.Close()
        close(done)
    }()
    select {
    case <-done:
    case <-time.After(2 * time.Second):
        t.Fatal("graceful shutdown did not join worker")
    }
    select {
    case <-received:
    default:
        t.Fatal("queued event lost during graceful shutdown")
    }
}

func shortSocketPath(t *testing.T) string {
    t.Helper()
    dir, err := os.MkdirTemp("/tmp", "fg-wal-test-")
    if err != nil {
        t.Fatal(err)
    }
    t.Cleanup(func() { _ = os.RemoveAll(dir) })
    return filepath.Join(dir, "h.sock")
}

type ackPostPeer struct {
    net.Listener
    wg sync.WaitGroup
}

func startAckPostPeer(t *testing.T, path string, events chan<- PostLLMEvent) *ackPostPeer {
    t.Helper()
    listener, err := listenUnix(path)
    if err != nil {
        t.Fatal(err)
    }
    peer := &ackPostPeer{Listener: listener}
    peer.wg.Add(1)
    go func() {
        defer peer.wg.Done()
        for {
            conn, err := listener.Accept()
            if err != nil {
                return
            }
            scanner := bufio.NewScanner(conn)
            for scanner.Scan() {
                var request struct {
                    JSONRPC string       `json:"jsonrpc"`
                    ID      int64        `json:"id"`
                    Method  string       `json:"method"`
                    Params  PostLLMEvent `json:"params"`
                }
                if json.Unmarshal(scanner.Bytes(), &request) != nil {
                    break
                }
                if request.JSONRPC != "2.0" || request.Method != "post_llm" || request.ID == 0 {
                    continue
                }
                events <- request.Params
                _ = json.NewEncoder(conn).Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "ok": true, "event_id": request.Params.RequestID, "deduped": false})
            }
            _ = conn.Close()
        }
    }()
    t.Cleanup(func() {
        _ = listener.Close()
        peer.wg.Wait()
    })
    return peer
}

func TestSpoolRequiresIngestAcknowledgement(t *testing.T) {
    socketPath := shortSocketPath(t)
    listener := startNotificationPeer(t, socketPath, make(chan PostLLMEvent, 1))
    defer listener.Close()
    spool, err := NewSpool(SpoolConfig{Dir: t.TempDir(), SocketPath: socketPath, MaxQueue: 1, MaxRecords: 1, MaxBytes: 1 << 20, WriteTimeout: 20 * time.Millisecond})
    if err != nil {
        t.Fatal(err)
    }
    defer spool.Close()
    if !spool.Enqueue(testEvent("ack-required")) {
        t.Fatal("enqueue failed")
    }
    if err := spool.Flush(context.Background()); err == nil {
        t.Fatal("one-way notification peer must not be treated as an acknowledgement")
    }
    if spool.Pending() != 1 || spool.Delivered() != 0 {
        t.Fatalf("unacknowledged event was removed: pending=%d delivered=%d", spool.Pending(), spool.Delivered())
    }
}

func TestSpoolIngestAcknowledgementSettlesWAL(t *testing.T) {
    socketPath := shortSocketPath(t)
    events := make(chan PostLLMEvent, 1)
    listener := startAckPostPeer(t, socketPath, events)
    defer listener.Close()
    spool, err := NewSpool(SpoolConfig{Dir: t.TempDir(), SocketPath: socketPath, MaxQueue: 1, MaxRecords: 1, MaxBytes: 1 << 20, WriteTimeout: 100 * time.Millisecond})
    if err != nil {
        t.Fatal(err)
    }
    defer spool.Close()
    if !spool.Enqueue(testEvent("ack-accepted")) {
        t.Fatal("enqueue failed")
    }
    if err := spool.Flush(context.Background()); err != nil {
        t.Fatal(err)
    }
    if spool.Pending() != 0 || spool.Delivered() != 1 {
        t.Fatalf("acknowledged event not settled: pending=%d delivered=%d", spool.Pending(), spool.Delivered())
    }
}

func startNotificationPeer(t *testing.T, path string, events chan<- PostLLMEvent) *ackPostPeer {
    t.Helper()
    listener, err := listenUnix(path)
    if err != nil {
        t.Fatal(err)
    }
    peer := &ackPostPeer{Listener: listener}
    peer.wg.Add(1)
    go func() {
        defer peer.wg.Done()
        for {
            conn, err := listener.Accept()
            if err != nil {
                return
            }
            scanner := bufio.NewScanner(conn)
            for scanner.Scan() {
                var notification struct {
                    JSONRPC string       `json:"jsonrpc"`
                    Method  string       `json:"method"`
                    Params  PostLLMEvent `json:"params"`
                }
                if json.Unmarshal(scanner.Bytes(), &notification) != nil {
                    break
                }
                if notification.JSONRPC != "2.0" || notification.Method != "post_llm" {
                    continue
                }
                select {
                case events <- notification.Params:
                default:
                }
            }
            _ = conn.Close()
        }
    }()
    t.Cleanup(func() {
        _ = listener.Close()
        peer.wg.Wait()
    })
    return peer
}

