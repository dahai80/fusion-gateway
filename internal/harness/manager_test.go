package harness

import (
    "context"
    "path/filepath"
    "testing"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
)

func TestManagerSameWALReloadPreservesQueuedEvents(t *testing.T) {
    dir := t.TempDir()
    socketPath := shortSocketPath(t)
    cfg := config.HarnessConfig{Enabled: true, SocketPath: socketPath, WALDir: dir, Timeout: 50 * time.Millisecond, RetryBackoff: 10 * time.Millisecond, MaxRetries: 100}
    manager := NewManager()
    defer manager.Close()
    if err := manager.Configure(cfg); err != nil {
        t.Fatal(err)
    }
    manager.mu.RLock()
    initialSpool := manager.spool
    manager.mu.RUnlock()
    if initialSpool == nil {
        t.Fatal("enabled manager has no spool")
    }
    if !manager.PostLLM(testEvent("reload-survivor")) {
        t.Fatal("initial event was not queued")
    }
    if err := manager.Configure(cfg); err != nil {
        t.Fatal(err)
    }
    received := make(chan PostLLMEvent, 2)
    listener := startNotificationPeer(t, socketPath, received)
    defer listener.Close()
    changed := cfg
    changed.MaxQueue = cfg.MaxQueue + 1
    if err := manager.Configure(changed); err != nil {
        t.Fatal(err)
    }
    select {
    case event := <-received:
        if event.RequestID != "reload-survivor" {
            t.Fatalf("wrong event after same-WAL reload: %#v", event)
        }
    case <-time.After(2 * time.Second):
        t.Fatal("same-WAL hot reload lost queued event")
    }
    select {
    case duplicate := <-received:
        t.Fatalf("same-WAL hot reload delivered duplicate event: %#v", duplicate)
    case <-time.After(100 * time.Millisecond):
    }
}

func TestManagerHotReloadLifecycle(t *testing.T) {
    first := newTestUDSPeer(t, func(call testRPC) any {
        return map[string]any{"proceed": true, "spent_tokens": 1, "limit_tokens": 10}
    })
    manager := NewManager()
    defer manager.Close()
    manager.Configure(config.HarnessConfig{})
    if decision, err := manager.PreLLM(context.Background(), PreLLMRequest{HighRisk: true}); err != nil || !decision.Proceed {
        t.Fatalf("disabled manager must be inert: %#v %v", decision, err)
    }
    enabled := config.HarnessConfig{Enabled: true, SocketPath: first.path, WALDir: filepath.Join(t.TempDir(), "one"), Timeout: 50 * time.Millisecond, RetryBackoff: time.Millisecond}
    if err := manager.Configure(enabled); err != nil {
        t.Fatal(err)
    }
    if _, err := manager.PreLLM(context.Background(), PreLLMRequest{Model: "test-model"}); err != nil {
        t.Fatal(err)
    }
    second := newTestUDSPeer(t, func(call testRPC) any {
        return map[string]any{"proceed": true, "spent_tokens": 2, "limit_tokens": 20}
    })
    replacement := enabled
    replacement.SocketPath = second.path
    replacement.WALDir = filepath.Join(t.TempDir(), "two")
    if err := manager.Configure(replacement); err != nil {
        t.Fatal(err)
    }
    decision, err := manager.PreLLM(context.Background(), PreLLMRequest{Model: "test-model"})
    if err != nil || decision.LimitTokens != 20 {
        t.Fatalf("hot reload kept stale peer: %#v %v", decision, err)
    }
    if err := manager.Configure(config.HarnessConfig{}); err != nil {
        t.Fatal(err)
    }
    if manager.PostLLM(testEvent("disabled")) {
        t.Fatal("disabled manager accepted post event")
    }
}
