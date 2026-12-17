package harness

import (
    "context"
    "testing"
    "time"
)

func TestSpoolStartReplaysRecoveredRecordsWithoutNewInput(t *testing.T) {
    dir := t.TempDir()
    socketPath := shortSocketPath(t)
    cfg := SpoolConfig{Dir: dir, SocketPath: socketPath, MaxQueue: 2, MaxRecords: 2, MaxBytes: 1 << 20, RetryBackoff: time.Millisecond}
    first, err := NewSpool(cfg)
    if err != nil {
        t.Fatal(err)
    }
    if !first.Enqueue(testEvent("recovered")) {
        t.Fatal("enqueue failed")
    }
    if err := first.Flush(context.Background()); err == nil {
        t.Fatal("dead socket expected")
    }
    first.Close()
    received := make(chan PostLLMEvent, 1)
    listener := startNotificationPeer(t, socketPath, received)
    defer listener.Close()
    restarted, err := NewSpool(cfg)
    if err != nil {
        t.Fatal(err)
    }
    restarted.Start(context.Background())
    defer restarted.Close()
    select {
    case event := <-received:
        if event.RequestID != "recovered" {
            t.Fatalf("wrong replayed event: %#v", event)
        }
    case <-time.After(time.Second):
        t.Fatal("recovered WAL did not replay on Start without new input")
    }
}
