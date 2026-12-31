package harness

import (
    "bufio"
    "context"
    "encoding/json"
    "errors"
    "fmt"
    "io"
    "log/slog"
    "net"
    "strings"
    "sync"
    "sync/atomic"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/safego"

    "github.com/fusion-gateway/fusion-gateway/internal/taskidentity"
)

var ErrFailClosed = errors.New("harness pre_llm unavailable; high-risk request denied")

type BudgetDeniedError struct {
    Code        string
    Reason      string
    SpentTokens int64
    LimitTokens int64
}

func (e *BudgetDeniedError) Error() string {
    return e.Code + ": " + e.Reason
}

type Message struct {
    Role       string `json:"role"`
    Content    any    `json:"content"`
    ToolCalls  any    `json:"tool_calls,omitempty"`
    ToolCallID string `json:"tool_call_id,omitempty"`
}

type PreLLMRequest struct {
    TaskIdentity *taskidentity.Identity
    LocalReservationID string
    RequestID string
    TenantID  string
    TraceID   string
    Model     string
    NodeLabel string
    GraphID   string
    SessionID string
    Role      string
    PlanMode  string
    BudgetTokens int64
    RawTokens int64
    CacheMissRatio float64
    Messages  []Message
    HighRisk  bool
}

type PreLLMDecision struct {
    Proceed     bool
    Reason      string
    Messages    []Message
    SpentTokens int64
    LimitTokens int64
}

type GateConfig struct {
    SocketPath  string
    Timeout     time.Duration
    CacheEntries int
    LocalBudgetTokens int64
}

type budgetBucket struct {
    key          string
    spent        int64
    localSpent   int64
    limit        int64
    reserved     int64
    reservations map[string]reservation
    refreshed    time.Time
}
type Gate struct {
    socketPath  string
    timeout     time.Duration
    cacheEntries int
    localBudget  int64
    nextID      atomic.Int64
    checkSem    chan struct{}
    mu          sync.Mutex
    conn        net.Conn
    reader      *bufio.Reader
    buckets     map[string]*budgetBucket
}

type Usage struct {
    TaskIdentity *taskidentity.Identity
    LocalReservationID string
    RequestID    string
    TenantID     string
    SessionID    string
    MeteredTokens int64
}

func NewGate(cfg GateConfig) *Gate {
    timeout := cfg.Timeout
    if timeout <= 0 || timeout > 50*time.Millisecond {
        timeout = 50 * time.Millisecond
    }
    entries := cfg.CacheEntries
    if entries <= 0 {
        entries = 1024
    }
    return &Gate{socketPath: cfg.SocketPath, timeout: timeout, cacheEntries: entries, localBudget: cfg.LocalBudgetTokens, checkSem: make(chan struct{}, 32), buckets: make(map[string]*budgetBucket)}
}

type rpcRequest struct {
    JSONRPC string `json:"jsonrpc"`
    ID      int64  `json:"id,omitempty"`
    Method  string `json:"method"`
    Params  any    `json:"params,omitempty"`
}

type rpcResponse struct {
    JSONRPC string          `json:"jsonrpc"`
    ID      int64           `json:"id"`
    OK      bool            `json:"ok"`
    Protocol string         `json:"protocol"`
    Version string          `json:"version"`
    Verdict string          `json:"verdict"`
    EventID string          `json:"event_id"`
    Result  json.RawMessage `json:"result"`
    Error   json.RawMessage `json:"error"`
}

func (g *Gate) Close() error {
    g.mu.Lock()
    defer g.mu.Unlock()
    return g.closeLocked()
}

func (g *Gate) closeLocked() error {
    if g.conn == nil {
        return nil
    }
    err := g.conn.Close()
    g.conn = nil
    g.reader = nil
    return err
}

type gateResult struct {
    decision PreLLMDecision
    err      error
}

func (g *Gate) deadlineDecision(ctx context.Context, req PreLLMRequest, cause error) (PreLLMDecision, error) {
    if errors.Is(cause, context.Canceled) && errors.Is(ctx.Err(), context.Canceled) {
        return PreLLMDecision{}, context.Canceled
    }
    err := fmt.Errorf("harness pre_llm hard deadline: %w", cause)
    slog.Warn("harness pre_llm gate failed", "high_risk", req.HighRisk, "error", err)
    if req.HighRisk {
        return PreLLMDecision{}, fmt.Errorf("%w: %v", ErrFailClosed, err)
    }
    return PreLLMDecision{Proceed: true}, nil
}

func (g *Gate) Check(ctx context.Context, req PreLLMRequest) (PreLLMDecision, error) {
    parentCtx := ctx
    ctx, cancel := context.WithTimeout(ctx, g.timeout)
    defer cancel()
    for !g.mu.TryLock() {
        if err := ctx.Err(); err != nil {
            return g.deadlineDecision(parentCtx, req, err)
        }
        select {
        case <-time.After(time.Millisecond):
        case <-ctx.Done():
            return g.deadlineDecision(parentCtx, req, ctx.Err())
        }
    }
    bucket, cached, denied := g.reserveLocked(req)
    var spent, limit int64
    if bucket != nil {
        spent, limit = bucket.spent+bucket.reserved, bucket.limit
    }
    g.mu.Unlock()
    if denied != nil {
        return PreLLMDecision{Proceed: false, SpentTokens: spent, LimitTokens: limit}, denied
    }
    release := true
    defer func() {
        if release {
            g.releaseReservation(req)
        }
    }()
    if cached && (req.TaskIdentity == nil || !req.HighRisk) {
        release = false
        return PreLLMDecision{Proceed: true, SpentTokens: spent, LimitTokens: limit}, nil
    }
    if ctx.Err() != nil {
        return g.deadlineDecision(parentCtx, req, ctx.Err())
    }
    select {
    case g.checkSem <- struct{}{}:
    default:
        err := errors.New("harness pre_llm concurrency bound reached")
        slog.Warn("harness pre_llm gate failed", "high_risk", req.HighRisk, "error", err)
        if req.HighRisk {
            return PreLLMDecision{}, fmt.Errorf("%w: %v", ErrFailClosed, err)
        }
        return PreLLMDecision{Proceed: true}, nil
    }
    result := make(chan gateResult, 1)
    safego.Go("harness.pre_llm.check", func() {
        defer func() { <-g.checkSem }()
        decision, err := g.check(ctx, req)
        result <- gateResult{decision: decision, err: err}
    })
    var decision PreLLMDecision
    var err error
    select {
    case checked := <-result:
        decision, err = checked.decision, checked.err
    case <-ctx.Done():
        err = fmt.Errorf("harness pre_llm hard deadline: %w", ctx.Err())
    }
    if errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
        slog.Warn("harness pre_llm gate failed", "high_risk", req.HighRisk, "error", err)
        if req.HighRisk {
            return PreLLMDecision{}, fmt.Errorf("%w: %v", ErrFailClosed, err)
        }
        return PreLLMDecision{Proceed: true}, nil
    }
    if err == nil {
        if decision.Proceed {
            release = false
            g.mu.Lock()
            g.cacheDecisionLocked(req, decision)
            g.mu.Unlock()
            return decision, nil
        }
        return decision, &BudgetDeniedError{Code: "L3_GLOBAL_BUDGET_EXHAUSTED", Reason: decision.Reason, SpentTokens: decision.SpentTokens, LimitTokens: decision.LimitTokens}
    }
    if ctx.Err() != nil {
        return g.deadlineDecision(parentCtx, req, ctx.Err())
    }
    slog.Warn("harness pre_llm gate failed", "high_risk", req.HighRisk, "error", err)
    if req.HighRisk {
        return decision, fmt.Errorf("%w: %v", ErrFailClosed, err)
    }
    return PreLLMDecision{Proceed: true}, nil
}

func (g *Gate) check(ctx context.Context, req PreLLMRequest) (PreLLMDecision, error) {
    var decision PreLLMDecision
    if strings.TrimSpace(g.socketPath) == "" {
        return decision, errors.New("harness socket path is empty")
    }
    ctx, cancel := context.WithTimeout(ctx, g.timeout)
    defer cancel()
    for {
        if err := ctx.Err(); err != nil {
            return decision, fmt.Errorf("harness pre_llm wait deadline: %w", err)
        }
        if g.mu.TryLock() {
            break
        }
        timer := time.NewTimer(time.Millisecond)
        select {
        case <-timer.C:
        case <-ctx.Done():
            if !timer.Stop() {
                <-timer.C
            }
            return decision, fmt.Errorf("harness pre_llm wait deadline: %w", ctx.Err())
        }
    }
    defer g.mu.Unlock()
    if err := ctx.Err(); err != nil {
        return decision, err
    }
    if g.conn == nil {
        conn, err := (&net.Dialer{}).DialContext(ctx, "unix", g.socketPath)
        if err != nil {
            return decision, err
        }
        g.conn = conn
        g.reader = bufio.NewReaderSize(conn, 64*1024)
        if err := g.callLocked(ctx, "hello", map[string]any{"protocol": "fusion-telemetry", "version": "1.0"}, nil); err != nil {
            _ = g.closeLocked()
            return decision, fmt.Errorf("harness hello: %w", err)
        }
    }
    params := map[string]any{
        "request_id": req.RequestID,
        "trace_id": req.TraceID,
        "model": req.Model,
        "node_label": req.NodeLabel,
        "graph_id": req.GraphID,
        "session_id": req.SessionID,
        "role": req.Role,
        "plan_mode": req.PlanMode,
        "budget_tokens": req.BudgetTokens,
        "raw_tokens": req.RawTokens,
        "cache_miss_ratio": req.CacheMissRatio,
        "messages": req.Messages,
    }
    // This socket has no authenticated producer ingress; keep task identity local.
    var result struct {
        Verdict string `json:"verdict"`
    }
    if err := g.callLocked(ctx, "pre_llm", params, &result); err != nil {
        _ = g.closeLocked()
        return decision, err
    }
    decision.Proceed = result.Verdict == "pass"
    if !decision.Proceed {
        decision.Reason = "harness policy blocked request"
    }
    return decision, nil
}

func (g *Gate) callLocked(ctx context.Context, method string, params any, result any) error {
    id := g.nextID.Add(1)
    line, err := json.Marshal(rpcRequest{JSONRPC: "2.0", ID: id, Method: method, Params: params})
    if err != nil {
        return err
    }
    line = append(line, '\n')
    deadline, ok := ctx.Deadline()
    if !ok {
        deadline = time.Now().Add(g.timeout)
    }
    conn := g.conn
    reader := g.reader
    interrupted := make(chan error, 1)
    interrupt := make(chan struct{})
    watcherDone := make(chan struct{})
    safego.Go("harness.pre_llm.cancel", func() {
        defer close(watcherDone)
        select {
        case <-interrupt:
        case <-ctx.Done():
            interrupted <- conn.SetDeadline(time.Now())
        }
    })
    defer func() {
        close(interrupt)
        <-watcherDone
        select {
        case err := <-interrupted:
            if err != nil {
                slog.Warn("harness request interruption failed", "error", err)
            }
        default:
        }
    }()
    if err := conn.SetDeadline(deadline); err != nil {
        return err
    }
    written, err := conn.Write(line)
    if err != nil {
        return err
    }
    if written != len(line) {
        return io.ErrShortWrite
    }
    responseLine, err := reader.ReadSlice('\n')
    if err != nil {
        if errors.Is(err, bufio.ErrBufferFull) {
            return errors.New("harness response exceeds 64KiB buffer")
        }
        if errors.Is(err, io.EOF) {
            return errors.New("harness closed connection")
        }
        return err
    }
    if len(responseLine) > 1<<20 {
        return errors.New("harness response exceeds 1MiB")
    }
    var response rpcResponse
    if err := json.Unmarshal(responseLine, &response); err != nil {
        return err
    }
    if response.ID != id {
        return fmt.Errorf("harness response id mismatch: got %d want %d", response.ID, id)
    }
    if len(response.Error) > 0 && string(response.Error) != "null" {
        var message string
        if err := json.Unmarshal(response.Error, &message); err != nil {
            message = string(response.Error)
        }
        return fmt.Errorf("harness %s failed: %s", method, message)
    }
    if !response.OK {
        return fmt.Errorf("harness %s returned unsuccessful response", method)
    }
    if result != nil {
        if len(response.Result) > 0 {
            return json.Unmarshal(response.Result, result)
        }
        encoded, err := json.Marshal(response)
        if err != nil {
            return err
        }
        return json.Unmarshal(encoded, result)
    }
    return nil
}
