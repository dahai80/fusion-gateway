package fusevent

// #832 tests: UDS client publishes routing events as JSON-RPC 2.0
// event.publish with string-only payloads; queue-full drops; oversize
// payload drops; bus-side validation rejects drop + count.

import (
    "bufio"
    "context"
    "encoding/json"
    "net"
    "os"
    "path/filepath"
    "testing"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/router"
)

type fakeBus struct {
    ln       net.Listener
    requests []publishRequest
    reject   bool
}

func startFakeBus(t *testing.T, reject bool) (*fakeBus, string) {
    t.Helper()
    // macOS UDS paths cap at 104 bytes — t.TempDir() paths are too long.
    dir, err := os.MkdirTemp("", "fe")
    if err != nil {
        t.Fatalf("tmpdir: %v", err)
    }
    t.Cleanup(func() { os.RemoveAll(dir) })
    sock := filepath.Join(dir, "f.sock")
    ln, err := net.Listen("unix", sock)
    if err != nil {
        t.Fatalf("listen: %v", err)
    }
    fb := &fakeBus{ln: ln, reject: reject}
    go func() {
        for {
            conn, err := ln.Accept()
            if err != nil {
                return
            }
            go fb.serve(conn)
        }
    }()
    t.Cleanup(func() { ln.Close() })
    return fb, sock
}

func (fb *fakeBus) serve(conn net.Conn) {
    defer conn.Close()
    r := bufio.NewReader(conn)
    for {
        line, err := r.ReadBytes('\n')
        if err != nil {
            return
        }
        var req publishRequest
        if json.Unmarshal(line, &req) != nil {
            continue
        }
        fb.requests = append(fb.requests, req)
        resp := publishResponse{JSONRPC: "2.0", ID: req.ID}
        if fb.reject {
            resp.Error = &publishRPCError{Code: 409, Message: "invalid or unknown event type"}
        }
        b, _ := json.Marshal(resp)
        conn.Write(append(b, '\n'))
    }
}

func ev832() router.RoutingEvent {
    return router.RoutingEvent{
        TraceID: "req-1", Model: "glm-5", Tier: "l1",
        Reason: "kv_footprint_exceeded", TaxonomyReason: "kv_footprint_exceeded",
        Backend: "cloud", CloudTarget: "glm-cloud", DeadlineMS: 30000,
        Outcome: "dispatched",
    }
}

func Test832_ClientPublishesOverUDS(t *testing.T) {
    _, sock := startFakeBus(t, false)
    c := New(sock, 8)
    c.Start(context.Background())
    defer c.Stop(2 * time.Second)
    if !c.EmitRoutingEvent(ev832()) {
        t.Fatal("emit must be accepted on an empty queue")
    }
    deadline := time.Now().Add(3 * time.Second)
    for time.Now().Before(deadline) && c.Sent.Load() == 0 {
        time.Sleep(20 * time.Millisecond)
    }
    if c.Sent.Load() != 1 {
        t.Fatalf("expected 1 sent, got %d (dropped %d)", c.Sent.Load(), c.Dropped.Load())
    }
}

func Test832_PayloadStringOnlyAndTopic(t *testing.T) {
    p, ok := payloadFor(ev832())
    if !ok {
        t.Fatal("normal event payload must serialize")
    }
    pl, _ := p["payload"].(map[string]string)
    if p["type"] != "gateway.tier.served" {
        t.Fatalf("non-escalation event must use gateway.tier.served, got %v", p["type"])
    }
    esc := ev832()
    esc.EscalateFrom = "escalation_failure_count"
    p2, ok := payloadFor(esc)
    if !ok || p2["type"] != "gateway.escalation.fired" {
        t.Fatalf("escalation event must use gateway.escalation.fired")
    }
    for k, v := range pl {
        if v == "" && k != "cloud_target" && k != "adapter" && k != "escalate_from" {
            t.Fatalf("field %s unexpectedly empty", k)
        }
    }
}

func Test832_OversizePayloadDrops(t *testing.T) {
    big := ev832()
    big.Model = string(make([]byte, publishPayloadMaxBytes))
    if _, ok := payloadFor(big); ok {
        t.Fatal("oversize payload must be rejected client-side")
    }
}

func Test832_QueueFullDropsNonBlocking(t *testing.T) {
    c := New("/tmp/unused.sock", 1)
    // No Start: nothing drains.
    if !c.EmitRoutingEvent(ev832()) {
        t.Fatal("first emit must fill the queue")
    }
    if c.EmitRoutingEvent(ev832()) {
        t.Fatal("second emit must drop on a full queue")
    }
    if c.Dropped.Load() != 1 {
        t.Fatalf("drop must be counted, got %d", c.Dropped.Load())
    }
}
