package fusevent

// fusion-event UDS bus client (#832): publishes routing-decision events
// to the fusion-event daemon over JSON-RPC 2.0 (NDJSON framed) via the
// event.publish method (fusion-event#19 reserved gateway.* kinds).
//
// Contract (mirrors the ops emitter, #689):
//   - Emit NEVER blocks: full queue drops + counts, hot path untouched.
//   - The flush worker never crashes the gateway; UDS errors reconnect
//     with jittered backoff, undeliverable events drop + count.
//   - Payload is metadata-only: every value is a string, serialized cap
//     16KB (fusion-event event.publish validation).

import (
    "bufio"
    "context"
    "encoding/json"
    "log/slog"
    "net"
    "strconv"
    "sync/atomic"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/jitter"
    "github.com/fusion-gateway/fusion-gateway/internal/lifecycle"
    "github.com/fusion-gateway/fusion-gateway/internal/router"
)

// publishPayloadMaxBytes mirrors fusion-event's event.publish cap.
const publishPayloadMaxBytes = 16384

// topicFor maps a routing event to the reserved external kind. Escalation
// carries its own kind so fusion-event rule authors can match the two
// steering surfaces separately; everything else lands on gateway.tier.served.
func topicFor(ev router.RoutingEvent) string {
    if ev.EscalateFrom != "" {
        return "gateway.escalation.fired"
    }
    return "gateway.tier.served"
}

// Client implements router.RoutingEventSink over the fusion-event UDS.
type Client struct {
    socketPath string
    events     chan router.RoutingEvent
    worker     *lifecycle.Worker
    started    atomic.Bool

    Emitted  atomic.Int64
    Dropped  atomic.Int64
    Sent     atomic.Int64
    Connects atomic.Int64
}

// New builds the client. Call Start to launch the flush worker.
func New(socketPath string, maxQueue int) *Client {
    if maxQueue <= 0 {
        maxQueue = 512
    }
    return &Client{
        socketPath: socketPath,
        events:     make(chan router.RoutingEvent, maxQueue),
    }
}

// Start launches the flush worker (lifecycle.Worker — joined on shutdown).
func (c *Client) Start(ctx context.Context) {
    if !c.started.CompareAndSwap(false, true) {
        slog.Warn("fusevent client: already started")
        return
    }
    c.worker = lifecycle.Start(ctx, "fusevent-client", c.run)
}

// Worker exposes the flush worker so main's EI10 bgWorker teardown can
// Stop (cancel + join) it during shutdown. Nil before Start.
func (c *Client) Worker() *lifecycle.Worker {
    return c.worker
}

// Stop cancels the worker and joins it.
func (c *Client) Stop(_ time.Duration) {
    if !c.started.Load() || c.worker == nil {
        return
    }
    c.worker.Stop()
}

// EmitRoutingEvent enqueues one routing event. Returns true if accepted,
// false if dropped. Never blocks, never errors.
func (c *Client) EmitRoutingEvent(ev router.RoutingEvent) bool {
    select {
    case c.events <- ev:
        c.Emitted.Add(1)
        return true
    default:
        d := c.Dropped.Add(1)
        if d == 1 || d%100 == 0 {
            slog.Warn("fusevent client queue full, dropped", "total_dropped", d)
        }
        return false
    }
}

// publishRequest is one JSON-RPC 2.0 request over the NDJSON UDS framing.
type publishRequest struct {
    JSONRPC string         `json:"jsonrpc"`
    ID      int            `json:"id"`
    Method  string         `json:"method"`
    Params  map[string]any `json:"params"`
}

type publishResponse struct {
    JSONRPC string          `json:"jsonrpc"`
    ID      int             `json:"id"`
    Error   *publishRPCError `json:"error"`
    Result  json.RawMessage `json:"result"`
}

type publishRPCError struct {
    Code    int    `json:"code"`
    Message string `json:"message"`
}

// payloadFor builds the event.publish params. All values are strings
// (fusion-event metadata-only rule); oversized payloads are rejected
// client-side (drop + count, matching the emit contract).
func payloadFor(ev router.RoutingEvent) (map[string]any, bool) {
    p := map[string]any{
        "type": topicFor(ev),
        "payload": map[string]string{
            "trace_id":        ev.TraceID,
            "model":           ev.Model,
            "tier":            ev.Tier,
            "routing_reason":  ev.Reason,
            "reason_taxonomy": ev.TaxonomyReason,
            "backend":         ev.Backend,
            "cloud_target":    ev.CloudTarget,
            "adapter":         ev.Adapter,
            "escalate_from":   ev.EscalateFrom,
            "deadline_ms":     strconv.Itoa(ev.DeadlineMS),
            "outcome":         ev.Outcome,
        },
    }
    b, err := json.Marshal(p)
    if err != nil || len(b) > publishPayloadMaxBytes {
        return nil, false
    }
    return p, true
}

func (c *Client) run(ctx context.Context) {
    var conn net.Conn
    var reader *bufio.Reader
    backoff := time.Second
    id := 0

    dial := func() bool {
        d := net.Dialer{Timeout: 3 * time.Second}
        nc, err := d.DialContext(ctx, "unix", c.socketPath)
        if err != nil {
            return false
        }
        conn = nc
        reader = bufio.NewReader(nc)
        c.Connects.Add(1)
        backoff = time.Second
        return true
    }
    closeConn := func() {
        if conn != nil {
            conn.Close()
            conn = nil
            reader = nil
        }
    }
    defer closeConn()

    for {
        select {
        case ev := <-c.events:
            params, ok := payloadFor(ev)
            if !ok {
                c.Dropped.Add(1)
                continue
            }
            id++
            req := publishRequest{JSONRPC: "2.0", ID: id, Method: "event.publish", Params: params}
            line, err := json.Marshal(req)
            if err != nil {
                c.Dropped.Add(1)
                continue
            }
            line = append(line, '\n')
            if conn == nil && !dial() {
                c.Dropped.Add(1)
                time.Sleep(jitter.Duration(backoff))
                backoff = min(backoff*2, 30*time.Second)
                continue
            }
            conn.SetWriteDeadline(time.Now().Add(3 * time.Second))
            if _, err := conn.Write(line); err != nil {
                slog.Debug("fusevent client write failed", "error", err)
                closeConn()
                c.Dropped.Add(1)
                time.Sleep(jitter.Duration(backoff))
                backoff = min(backoff*2, 30*time.Second)
                continue
            }
            reader.Reset(conn)
            conn.SetReadDeadline(time.Now().Add(3 * time.Second))
            resp, err := reader.ReadBytes('\n')
            if err != nil || resp == nil {
                closeConn()
                c.Dropped.Add(1)
                continue
            }
            var pr publishResponse
            if err := json.Unmarshal(resp, &pr); err != nil || pr.Error != nil {
                // Validation reject (unknown type, oversized payload) is a
                // bus-side contract break: log loudly, drop, keep going.
                msg := ""
                if pr.Error != nil {
                    msg = pr.Error.Message
                }
                slog.Warn("fusevent publish rejected by fusion-event", "error", msg)
                c.Dropped.Add(1)
                continue
            }
            c.Sent.Add(1)
        case <-ctx.Done():
            return
        }
    }
}
