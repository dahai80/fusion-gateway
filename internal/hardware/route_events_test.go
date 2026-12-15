package hardware

import (
    "context"
    "net"
    "strings"
    "sync"
    "testing"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/lifecycle"
)

func Test845EventListenerBoundsIncompleteLines(t *testing.T) {
    server, client := net.Pipe()
    listener := newRouteEventListener("test.sock", func(event string) {})
    done := make(chan struct{})
    go func() {
        listener.readEvents(context.Background(), client)
        close(done)
    }()
    if _, err := server.Write([]byte(strings.Repeat("x", routeEventMaxLineBytes+1))); err != nil {
        t.Fatal(err)
    }
    select {
    case <-done:
    case <-time.After(time.Second):
        t.Fatal("oversize incomplete JSON line did not close connection")
    }
    server.Close()
}

func Test845EventListenerPreservesFragmentedJSONAcrossReadTimeout(t *testing.T) {
    server, client := net.Pipe()
    refreshed := make(chan string, 1)
    listener := newRouteEventListener("test.sock", func(event string) { refreshed <- event })
    done := make(chan struct{})
    go func() {
        listener.readEvents(context.Background(), client)
        close(done)
    }()
    if _, err := server.Write([]byte("{\"event\":\"pressure_")); err != nil {
        t.Fatal(err)
    }
    time.Sleep(250 * time.Millisecond)
    if _, err := server.Write([]byte("level_change\"}\n")); err != nil {
        t.Fatal(err)
    }
    select {
    case event := <-refreshed:
        if event != "pressure_level_change" {
            t.Fatalf("unexpected event: %s", event)
        }
    case <-time.After(time.Second):
        t.Fatal("fragmented event was discarded at read timeout")
    }
    server.Close()
    <-done
}

func Test845EventListenerRefreshesAndReconnects(t *testing.T) {
    path := "/tmp/fge845" + time.Now().Format("150405.000000") + ".sock"
    if len(path) >= 104 {
        t.Fatalf("UDS path too long: %d", len(path))
    }
    listener, err := net.Listen("unix", path)
    if err != nil {
        t.Fatal(err)
    }
    refreshed := make(chan string, 4)
    listener845 := newRouteEventListener(path, func(event string) { refreshed <- event })
    listener845.retryInterval = 10 * time.Millisecond
    ctx, cancel := context.WithCancel(context.Background())
    worker := lifecycle.Start(ctx, "route_event_test_845", listener845.run)
    defer worker.Stop()
    defer cancel()

    conn, err := listener.Accept()
    if err != nil {
        t.Fatal(err)
    }
    if _, err := conn.Write([]byte("{\"event\":\"pressure_level_change\",\"to\":2}\n")); err != nil {
        t.Fatal(err)
    }
    select {
    case got := <-refreshed:
        if got != "pressure_level_change" {
            t.Fatalf("unexpected event: %s", got)
        }
    case <-time.After(time.Second):
        t.Fatal("pressure transition did not trigger immediate refresh")
    }
    conn.Close()
    listener.Close()

    restarted, err := net.Listen("unix", path)
    if err != nil {
        t.Fatal(err)
    }
    defer restarted.Close()
    conn, err = restarted.Accept()
    if err != nil {
        t.Fatal(err)
    }
    defer conn.Close()
    if _, err := conn.Write([]byte("{\"event\":\"kv_eviction\",\"tier\":\"cold\",\"freed_bytes\":1073741824}\n")); err != nil {
        t.Fatal(err)
    }
    select {
    case got := <-refreshed:
        if got != "kv_eviction" {
            t.Fatalf("unexpected reconnect event: %s", got)
        }
    case <-time.After(time.Second):
        t.Fatal("reconnected listener did not refresh")
    }
    cancel()
    done := make(chan struct{})
    go func() {
        worker.Stop()
        close(done)
    }()
    select {
    case <-done:
    case <-time.After(time.Second):
        t.Fatal("listener did not stop promptly while blocked on socket read")
    }
}

func Test845EventListenerMissingSocketAndUnknownEvent(t *testing.T) {
    path := "/tmp/fge845-missing.sock"
    listener := newRouteEventListener(path, func(event string) {
        t.Errorf("missing socket must not refresh: %s", event)
    })
    listener.retryInterval = time.Millisecond
    ctx, cancel := context.WithCancel(context.Background())
    var wg sync.WaitGroup
    wg.Add(1)
    go func() {
        defer wg.Done()
        listener.run(ctx)
    }()
    time.Sleep(5 * time.Millisecond)
    cancel()
    wg.Wait()
}
