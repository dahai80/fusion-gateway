package harness

import (
    "context"
    "encoding/json"
    "fmt"
    "os"
    "path/filepath"
    "testing"
    "time"
)

func TestSpoolAutomaticallyReplaysAfterReconnect(t *testing.T) {
    dir := t.TempDir()
    socketPath := shortSocketPath(t)
    spool, err := NewSpool(SpoolConfig{Dir: dir, SocketPath: socketPath, MaxQueue: 2, MaxRecords: 2, MaxBytes: 1 << 20, RetryBackoff: 5 * time.Millisecond, MaxRetries: 20})
    if err != nil {
        t.Fatal(err)
    }
    spool.Start(context.Background())
    defer spool.Close()
    if !spool.Enqueue(testEvent("reconnected")) {
        t.Fatal("enqueue failed")
    }
    deadline := time.Now().Add(time.Second)
    for {
        spool.mu.Lock()
        attempts := spool.manifest.Attempts
        spool.mu.Unlock()
        if attempts > 0 || time.Now().After(deadline) {
            break
        }
        time.Sleep(time.Millisecond)
    }
    received := make(chan PostLLMEvent, 1)
    listener := startNotificationPeer(t, socketPath, received)
    defer listener.Close()
    select {
    case event := <-received:
        if event.RequestID != "reconnected" {
            t.Fatalf("wrong event: %#v", event)
        }
    case <-time.After(time.Second):
        t.Fatal("WAL did not reconnect without a new event or manual flush")
    }
}

func TestSpoolShutdownPersistsQueueDuringOutage(t *testing.T) {
    dir := t.TempDir()
    socketPath := shortSocketPath(t)
    spool, err := NewSpool(SpoolConfig{Dir: dir, SocketPath: socketPath, MaxQueue: 4, MaxRecords: 4, MaxBytes: 1 << 20, RetryBackoff: time.Hour, MaxRetries: 20})
    if err != nil {
        t.Fatal(err)
    }
    spool.Start(context.Background())
    for i := 0; i < 4; i++ {
        if !spool.Enqueue(testEvent(fmt.Sprintf("shutdown-%d", i))) {
            t.Fatal("enqueue failed")
        }
    }
    deadline := time.Now().Add(time.Second)
    for {
        spool.mu.Lock()
        attempts := spool.manifest.Attempts
        spool.mu.Unlock()
        if attempts > 0 || time.Now().After(deadline) {
            break
        }
        time.Sleep(time.Millisecond)
    }
    spool.Close()
    restarted, err := NewSpool(SpoolConfig{Dir: dir, SocketPath: socketPath, MaxQueue: 4, MaxRecords: 4, MaxBytes: 1 << 20})
    if err != nil {
        t.Fatal(err)
    }
    defer restarted.Close()
    if got := restarted.Pending(); got != 4 {
        t.Fatalf("shutdown lost durable events: got %d want 4", got)
    }
}

func TestWALRecoveryResetsStaleAckForEmptyLog(t *testing.T) {
    dir := t.TempDir()
    if err := os.WriteFile(filepath.Join(dir, walFileName), nil, 0o600); err != nil {
        t.Fatal(err)
    }
    manifest, _ := json.Marshal(walManifest{AckOffset: 4096})
    if err := os.WriteFile(filepath.Join(dir, walManifestName), manifest, 0o600); err != nil {
        t.Fatal(err)
    }
    spool, err := NewSpool(SpoolConfig{Dir: dir, SocketPath: shortSocketPath(t), MaxQueue: 1, MaxRecords: 1, MaxBytes: 1 << 20})
    if err != nil {
        t.Fatal(err)
    }
    defer spool.Close()
    if !spool.Enqueue(testEvent("fresh")) {
        t.Fatal("enqueue failed")
    }
    if err := spool.Flush(context.Background()); err == nil {
        t.Fatal("dead socket expected")
    }
    restarted, err := NewSpool(SpoolConfig{Dir: dir, SocketPath: shortSocketPath(t), MaxQueue: 1, MaxRecords: 1, MaxBytes: 1 << 20})
    if err != nil {
        t.Fatal(err)
    }
    defer restarted.Close()
    if restarted.Pending() != 1 {
        t.Fatalf("fresh record hidden by stale manifest ack: %d", restarted.Pending())
    }
}
