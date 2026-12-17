package harness

import (
    "bytes"
    "context"
    "fmt"
    "os"
    "path/filepath"
    "testing"
)

func TestSpoolPersistsQueuedEventsInOneBatch(t *testing.T) {
    dir := t.TempDir()
    spool, err := NewSpool(SpoolConfig{Dir: dir, SocketPath: shortSocketPath(t), MaxQueue: 16, MaxRecords: 16, MaxBytes: 1 << 20, BatchSize: 16})
    if err != nil {
        t.Fatal(err)
    }
    defer spool.Close()
    for i := 0; i < 16; i++ {
        if !spool.Enqueue(testEvent(fmt.Sprintf("batch-%d", i))) {
            t.Fatal("enqueue failed")
        }
    }
    _ = spool.Flush(context.Background())
    spool.mu.Lock()
    appends := spool.diskAppends
    spool.mu.Unlock()
    if appends != 1 {
        t.Fatalf("queued events persisted in %d disk appends, want 1", appends)
    }
    data, err := os.ReadFile(filepath.Join(dir, walFileName))
    if err != nil {
        t.Fatal(err)
    }
    if got := bytes.Count(data, walMagic); got != 16 {
        t.Fatalf("WAL contains %d records, want 16", got)
    }
}
