package harness

import (
    "context"
    "fmt"
    "testing"
    "time"
)

func TestSpoolParentCancellationPersistsEveryQueuedEvent(t *testing.T) {
    dir := t.TempDir()
    socketPath := shortSocketPath(t)
    cfg := SpoolConfig{Dir: dir, SocketPath: socketPath, MaxQueue: 8, MaxRecords: 8, MaxBytes: 1 << 20, BatchSize: 8, RetryBackoff: time.Hour, MaxRetries: 20}
    spool, err := NewSpool(cfg)
    if err != nil {
        t.Fatal(err)
    }
    ctx, cancel := context.WithCancel(context.Background())
    spool.Start(ctx)
    for i := 0; i < 8; i++ {
        if !spool.Enqueue(testEvent(fmt.Sprintf("cancel-%d", i))) {
            t.Fatal("enqueue failed")
        }
    }
    cancel()
    spool.Close()
    restarted, err := NewSpool(cfg)
    if err != nil {
        t.Fatal(err)
    }
    defer restarted.Close()
    if got := restarted.Pending(); got != 8 {
        t.Fatalf("cancellation lost queued events: got %d want 8", got)
    }
}
