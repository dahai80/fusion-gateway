package harness

import (
    "bufio"
    "bytes"
    "context"
    "encoding/binary"
    "encoding/json"
    "errors"
    "fmt"
    "hash/crc32"
    "io"
    "log/slog"
    "net"
    "os"
    "path/filepath"
    "sync"
    "sync/atomic"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/lifecycle"
)

const (
    walFileName      = "events.wal"
    walManifestName  = "manifest.json"
    walHeaderSize    = 12
    defaultMaxEvents = 4096
    defaultMaxBytes  = 64 << 20
)

var walMagic = []byte{'F', 'G', 'H', '1'}

var writeWALBytes = func(file *os.File, data []byte) (int, error) {
    return file.Write(data)
}

type TraceContext struct {
    WorkItemID string `json:"work_item_id"`
    DispatchID string `json:"dispatch_id"`
    BrainMode  string `json:"brain_mode"`
    AgentName  string `json:"agent_name"`
}

type PostLLMEvent struct {
    RequestID           string       `json:"request_id"`
    Provider            string       `json:"provider"`
    Model               string       `json:"model"`
    MeteredTokens       int64        `json:"metered_tokens"`
    RawTokens           int64        `json:"raw_tokens"`
    CachedTokens        int64        `json:"cached_tokens"`
    // #902 (RFC-012): explicit prompt/completion split and the trusted tenant
    // identity, so the Harness ledger can split measured input and output and
    // serve tenant-scoped usage queries. Additive JSON keys: older consumers
    // ignore them; older WAL entries decode as zero (missing-usage semantics
    // preserved — the legacy aggregates remain authoritative when zero).
    PromptTokens        int64        `json:"prompt_tokens,omitempty"`
    CompletionTokens    int64        `json:"completion_tokens,omitempty"`
    TenantID            string       `json:"tenant_id,omitempty"`
    GenerationDurationMS int64       `json:"generation_duration_ms"`
    Abort               bool         `json:"abort"`
    Error               string       `json:"error"`
    TraceContext        TraceContext `json:"trace_context"`
}

type SpoolConfig struct {
    SocketPath   string
    Dir          string
    MaxQueue     int
    MaxRecords   int
    MaxBytes     int64
    BatchSize    int
    MaxRetries   int
    RetryBackoff time.Duration
    WriteTimeout time.Duration
}

type walRecord struct {
    Event PostLLMEvent `json:"event"`
}

type walManifest struct {
    AckOffset int64 `json:"ack_offset"`
    Attempts  int   `json:"attempts"`
}

type pendingRecord struct {
    offset int64
    end    int64
    event  PostLLMEvent
}

type Spool struct {
    cfg       SpoolConfig
    queue     chan PostLLMEvent
    wake      chan struct{}
    flush     chan chan error
    worker    *lifecycle.Worker
    closeOnce sync.Once
    closed   atomic.Bool
    flushMu   sync.Mutex
    nextID    atomic.Int64
    mu        sync.Mutex
    records   []pendingRecord
    walSize   int64
    manifest  walManifest
    diskAppends int
    dropped   atomic.Int64
    delivered atomic.Int64
}

func NewSpool(cfg SpoolConfig) (*Spool, error) {
    if cfg.SocketPath == "" {
        return nil, errors.New("harness post_llm socket path is required")
    }
    if cfg.Dir == "" {
        return nil, errors.New("harness WAL directory is required")
    }
    if cfg.MaxQueue <= 0 {
        cfg.MaxQueue = 1024
    }
    if cfg.MaxRecords <= 0 {
        cfg.MaxRecords = defaultMaxEvents
    }
    if cfg.MaxBytes <= 0 {
        cfg.MaxBytes = defaultMaxBytes
    }
    if cfg.BatchSize <= 0 {
        cfg.BatchSize = 32
    }
    if cfg.MaxRetries <= 0 {
        cfg.MaxRetries = 8
    }
    if cfg.RetryBackoff <= 0 {
        cfg.RetryBackoff = 250 * time.Millisecond
    }
    if cfg.WriteTimeout <= 0 {
        cfg.WriteTimeout = 300 * time.Millisecond
    }
    if err := os.MkdirAll(cfg.Dir, 0o700); err != nil {
        return nil, err
    }
    if err := os.Chmod(cfg.Dir, 0o700); err != nil {
        return nil, err
    }
    s := &Spool{cfg: cfg, queue: make(chan PostLLMEvent, cfg.MaxQueue), wake: make(chan struct{}, 1), flush: make(chan chan error)}
    if err := s.recover(); err != nil {
        return nil, err
    }
    return s, nil
}

func (s *Spool) Start(ctx context.Context) {
    s.mu.Lock()
    if s.worker != nil {
        s.mu.Unlock()
        return
    }
    s.worker = lifecycle.Start(ctx, "harness.post_llm.wal", s.run)
    pending := len(s.records) > 0 || len(s.queue) > 0
    s.mu.Unlock()
    if pending {
        select {
        case s.wake <- struct{}{}:
        default:
        }
    }
}

func (s *Spool) Enqueue(event PostLLMEvent) bool {
    select {
    case s.queue <- event:
        select {
        case s.wake <- struct{}{}:
        default:
        }
        return true
    default:
        dropped := s.dropped.Add(1)
        if dropped == 1 || dropped%100 == 0 {
            slog.Warn("harness post_llm queue full; event dropped", "total_dropped", dropped)
        }
        return false
    }
}

func (s *Spool) Pending() int {
    s.mu.Lock()
    defer s.mu.Unlock()
    return len(s.records) + len(s.queue)
}

func (s *Spool) Dropped() int64 {
    return s.dropped.Load()
}

func (s *Spool) Delivered() int64 {
    return s.delivered.Load()
}

func (s *Spool) Flush(ctx context.Context) error {
    s.mu.Lock()
    worker := s.worker
    s.mu.Unlock()
    if worker == nil {
        s.flushMu.Lock()
        defer s.flushMu.Unlock()
        return s.flushOnce(ctx)
    }
    done := make(chan error, 1)
    select {
    case s.flush <- done:
    case <-ctx.Done():
        return ctx.Err()
    }
    select {
    case err := <-done:
        return err
    case <-ctx.Done():
        return ctx.Err()
    }
}

func (s *Spool) Close() {
    s.closeOnce.Do(func() {
        s.closed.Store(true)
        s.mu.Lock()
        worker := s.worker
        s.mu.Unlock()
        if worker != nil {
            worker.Stop()
            s.mu.Lock()
            s.worker = nil
            s.mu.Unlock()
        }
        drainCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
        if err := s.Flush(drainCtx); err != nil {
            slog.Warn("harness post_llm shutdown drain incomplete; WAL retained", "error", err)
        }
        cancel()
    })
}

func (s *Spool) run(ctx context.Context) {
    var retry <-chan time.Time
    var retryTimer *time.Timer
    defer func() {
        if retryTimer != nil {
            retryTimer.Stop()
        }
    }()
    for {
        select {
        case event := <-s.queue:
            batch := []PostLLMEvent{event}
        drain:
            for len(batch) < s.cfg.BatchSize {
                select {
                case next := <-s.queue:
                    batch = append(batch, next)
                default:
                    break drain
                }
            }
            if err := s.appendEvents(batch); err != nil {
                slog.Error("harness post_llm WAL append failed; events dropped", "count", len(batch), "error", err)
                s.dropped.Add(int64(len(batch)))
            }
        case done := <-s.flush:
            done <- s.flushOnce(ctx)
        case <-s.wake:
            if err := s.flushOnce(ctx); err != nil && ctx.Err() == nil {
                retry = s.resetRetry(retryTimer, s.backoffDelay())
            }
        case <-retry:
            retry = nil
            if err := s.flushOnce(ctx); err != nil && ctx.Err() == nil {
                retry = s.resetRetry(retryTimer, s.backoffDelay())
            }
        case <-ctx.Done():
            return
        }
    }
}

func (s *Spool) resetRetry(timer *time.Timer, delay time.Duration) <-chan time.Time {
    if timer == nil {
        return time.After(delay)
    }
    if !timer.Stop() {
        select {
        case <-timer.C:
        default:
        }
    }
    timer.Reset(delay)
    return timer.C
}

func (s *Spool) flushOnce(ctx context.Context) error {
    for {
        var first PostLLMEvent
        select {
        case first = <-s.queue:
        default:
            return s.deliverPending(ctx)
        }
        batch := []PostLLMEvent{first}
    drain:
        for len(batch) < s.cfg.BatchSize {
            select {
            case next := <-s.queue:
                batch = append(batch, next)
            default:
                break drain
            }
        }
        if err := s.appendEvents(batch); err != nil {
            s.dropped.Add(int64(len(batch)))
            return err
        }
    }
}

func (s *Spool) backoffDelay() time.Duration {
    s.mu.Lock()
    attempts := s.manifest.Attempts
    s.mu.Unlock()
    delay := s.cfg.RetryBackoff
    for i := 1; i < attempts && delay < 30*time.Second; i++ {
        delay *= 2
    }
    if delay > 30*time.Second {
        delay = 30 * time.Second
    }
    return delay
}

func (s *Spool) appendEvents(events []PostLLMEvent) error {
    if len(events) == 0 {
        return nil
    }
    s.mu.Lock()
    defer s.mu.Unlock()
    if len(s.records)+len(events) > s.cfg.MaxRecords {
        return fmt.Errorf("harness WAL record bound reached: %d", s.cfg.MaxRecords)
    }
    var buffer bytes.Buffer
    start := s.walSize
    offsets := make([]int64, 0, len(events))
    for _, event := range events {
        encoded, err := marshalWALRecord(walRecord{Event: event})
        if err != nil {
            return err
        }
        offsets = append(offsets, start+int64(buffer.Len()))
        buffer.Write(encoded)
    }
    if s.walSize+int64(buffer.Len()) > s.cfg.MaxBytes {
        return fmt.Errorf("harness WAL byte bound reached: %d", s.cfg.MaxBytes)
    }
    path := filepath.Join(s.cfg.Dir, walFileName)
    file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
    if err != nil {
        return err
    }
    written, writeErr := writeWALBytes(file, buffer.Bytes())
    if writeErr == nil && written != buffer.Len() {
        writeErr = io.ErrShortWrite
    }
    if writeErr == nil {
        writeErr = file.Sync()
    }
    if writeErr != nil {
        if written > 0 {
            if quarantineErr := s.quarantinePartialAppendLocked(start); quarantineErr != nil {
                writeErr = errors.Join(writeErr, quarantineErr)
            }
        }
        err = writeErr
    } else {
        s.diskAppends++
    }
    closeErr := file.Close()
    if err != nil {
        return err
    }
    if closeErr != nil {
        return closeErr
    }
    for i, event := range events {
        s.records = append(s.records, pendingRecord{offset: offsets[i], event: event})
    }
    for i := range s.records {
        if i+1 < len(s.records) {
            s.records[i].end = s.records[i+1].offset
        } else {
            s.records[i].end = s.walSize + int64(buffer.Len())
        }
    }
    s.walSize += int64(buffer.Len())
    return nil
}

func (s *Spool) quarantinePartialAppendLocked(start int64) error {
    path := filepath.Join(s.cfg.Dir, walFileName)
    file, err := os.OpenFile(path, os.O_RDWR, 0o600)
    if err != nil {
        return err
    }
    defer file.Close()
    info, err := file.Stat()
    if err != nil {
        return err
    }
    if info.Size() <= start {
        return nil
    }
    suffix := make([]byte, info.Size()-start)
    if _, err := file.ReadAt(suffix, start); err != nil {
        return err
    }
    quarantine := filepath.Join(s.cfg.Dir, fmt.Sprintf("events.corrupt-%d", time.Now().UnixNano()))
    if err := os.WriteFile(quarantine, suffix, 0o600); err != nil {
        return err
    }
    if err := file.Truncate(start); err != nil {
        return err
    }
    if err := file.Sync(); err != nil {
        return err
    }
    slog.Error("harness WAL partial append quarantined", "valid_bytes", start, "quarantine", quarantine)
    return nil
}

func (s *Spool) deliverPending(ctx context.Context) error {
    for {
        s.mu.Lock()
        if len(s.records) == 0 {
            s.mu.Unlock()
            return nil
        }
        record := s.records[0]
        s.mu.Unlock()
        if err := s.send(ctx, record.event); err != nil {
            if ctx.Err() != nil {
                return ctx.Err()
            }
            s.mu.Lock()
            s.manifest.Attempts++
            attempts := s.manifest.Attempts
            saveErr := s.saveManifestLocked()
            s.mu.Unlock()
            if saveErr != nil {
                return errors.Join(err, saveErr)
            }
            if s.closed.Load() || ctx.Err() != nil {
                return ctx.Err()
            }
            if attempts >= s.cfg.MaxRetries {
                slog.Error("harness post_llm retry bound reached; event dropped", "request_id", record.event.RequestID, "attempts", attempts)
                s.dropped.Add(1)
                if err := s.ackFirst(); err != nil {
                    return err
                }
                continue
            }
            return err
        }
        s.delivered.Add(1)
        if err := s.ackFirst(); err != nil {
            return err
        }
    }
}

func (s *Spool) send(ctx context.Context, event PostLLMEvent) error {
    dialer := net.Dialer{Timeout: s.cfg.WriteTimeout}
    conn, err := dialer.DialContext(ctx, "unix", s.cfg.SocketPath)
    if err != nil {
        return err
    }
    defer conn.Close()
    id := s.nextID.Add(1)
    request := rpcRequest{JSONRPC: "2.0", ID: id, Method: "post_llm", Params: event}
    line, err := json.Marshal(request)
    if err != nil {
        return err
    }
    line = append(line, '\n')
    deadline := time.Now().Add(s.cfg.WriteTimeout)
    if value, ok := ctx.Deadline(); ok && value.Before(deadline) {
        deadline = value
    }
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
    reader := bufio.NewReaderSize(conn, 64*1024)
    responseLine, err := reader.ReadSlice('\n')
    if err != nil {
        if errors.Is(err, bufio.ErrBufferFull) {
            return errors.New("harness post_llm acknowledgement exceeds 64KiB buffer")
        }
        return err
    }
    var response rpcResponse
    if err := json.Unmarshal(responseLine, &response); err != nil {
        return err
    }
    if response.ID != id {
        return fmt.Errorf("harness post_llm acknowledgement id mismatch: got %d want %d", response.ID, id)
    }
    if !response.OK || response.EventID != event.RequestID {
        return fmt.Errorf("harness post_llm event not acknowledged: %s", response.EventID)
    }
    return nil
}

func (s *Spool) ackFirst() error {
    s.mu.Lock()
    defer s.mu.Unlock()
    if len(s.records) == 0 {
        return nil
    }
    record := s.records[0]
    s.manifest.AckOffset = record.end
    s.manifest.Attempts = 0
    if err := s.saveManifestLocked(); err != nil {
        return err
    }
    s.records = s.records[1:]
    if len(s.records) == 0 {
        if err := s.compactLocked(); err != nil {
            return err
        }
    }
    return nil
}

func (s *Spool) compactLocked() error {
    s.walSize = 0
    s.manifest.AckOffset = 0
    if err := s.saveManifestLocked(); err != nil {
        return err
    }
    path := filepath.Join(s.cfg.Dir, walFileName)
    if err := os.Truncate(path, 0); err != nil {
        return err
    }
    file, err := os.OpenFile(path, os.O_WRONLY, 0o600)
    if err != nil {
        return err
    }
    defer file.Close()
    return file.Sync()
}

func (s *Spool) saveManifestLocked() error {
    payload, err := json.Marshal(s.manifest)
    if err != nil {
        return err
    }
    temp, err := os.CreateTemp(s.cfg.Dir, ".manifest-*")
    if err != nil {
        return err
    }
    tempName := temp.Name()
    defer os.Remove(tempName)
    if err := temp.Chmod(0o600); err != nil {
        _ = temp.Close()
        return err
    }
    if _, err := temp.Write(payload); err != nil {
        _ = temp.Close()
        return err
    }
    if err := temp.Sync(); err != nil {
        _ = temp.Close()
        return err
    }
    if err := temp.Close(); err != nil {
        return err
    }
    if err := os.Rename(tempName, filepath.Join(s.cfg.Dir, walManifestName)); err != nil {
        return err
    }
    return syncDir(s.cfg.Dir)
}

func syncDir(path string) error {
    dir, err := os.Open(path)
    if err != nil {
        return err
    }
    defer dir.Close()
    return dir.Sync()
}

func marshalWALRecord(record walRecord) ([]byte, error) {
    payload, err := json.Marshal(record)
    if err != nil {
        return nil, err
    }
    encoded := make([]byte, walHeaderSize+len(payload))
    copy(encoded[:4], walMagic)
    binary.BigEndian.PutUint32(encoded[4:8], uint32(len(payload)))
    binary.BigEndian.PutUint32(encoded[8:12], crc32.ChecksumIEEE(payload))
    copy(encoded[walHeaderSize:], payload)
    return encoded, nil
}

func (s *Spool) recover() error {
    manifestBytes, err := os.ReadFile(filepath.Join(s.cfg.Dir, walManifestName))
    if err != nil && !os.IsNotExist(err) {
        return err
    }
    if err == nil {
        if err := json.Unmarshal(manifestBytes, &s.manifest); err != nil {
            return fmt.Errorf("harness WAL manifest invalid: %w", err)
        }
    }
    file, err := os.OpenFile(filepath.Join(s.cfg.Dir, walFileName), os.O_CREATE|os.O_RDWR, 0o600)
    if err != nil {
        return err
    }
    defer file.Close()
    info, err := file.Stat()
    if err != nil {
        return err
    }
    if info.Size() > s.cfg.MaxBytes {
        return fmt.Errorf("harness recovered WAL exceeds byte bound: %d > %d", info.Size(), s.cfg.MaxBytes)
    }
    data := make([]byte, info.Size())
    if _, err := io.ReadFull(file, data); err != nil {
        return err
    }
    validEnd, corrupt := scanWAL(data)
    if corrupt {
        quarantine := filepath.Join(s.cfg.Dir, fmt.Sprintf("events.corrupt-%d", time.Now().UnixNano()))
        if err := os.WriteFile(quarantine, data[validEnd:], 0o600); err != nil {
            return err
        }
        if err := file.Truncate(validEnd); err != nil {
            return err
        }
        if err := file.Sync(); err != nil {
            return err
        }
        slog.Error("harness WAL corrupt or truncated suffix quarantined", "valid_bytes", validEnd, "quarantine", quarantine)
    }
    s.walSize = validEnd
    if validEnd == 0 {
        s.manifest.AckOffset = 0
    }
    if s.manifest.AckOffset < 0 || s.manifest.AckOffset > validEnd {
        return fmt.Errorf("harness WAL manifest ack offset out of bounds: %d", s.manifest.AckOffset)
    }
    offset := int64(0)
    for offset < validEnd {
        payloadLength := int64(binary.BigEndian.Uint32(data[offset+4 : offset+8]))
        end := offset + walHeaderSize + payloadLength
        if s.manifest.AckOffset > offset && s.manifest.AckOffset < end {
            return fmt.Errorf("harness WAL manifest ack offset splits record: %d", s.manifest.AckOffset)
        }
        if offset >= s.manifest.AckOffset {
            var record walRecord
            if err := json.Unmarshal(data[offset+walHeaderSize:end], &record); err != nil {
                return err
            }
            s.records = append(s.records, pendingRecord{offset: offset, end: end, event: record.Event})
            if len(s.records) > s.cfg.MaxRecords {
                return fmt.Errorf("harness recovered WAL exceeds record bound: %d", s.cfg.MaxRecords)
            }
        }
        offset = end
    }
    if len(s.records) > 0 {
        s.manifest.AckOffset = s.records[0].offset
    } else {
        s.walSize = 0
        s.manifest.AckOffset = 0
        if err := s.saveManifestLocked(); err != nil {
            return err
        }
        if validEnd > 0 {
            if err := file.Truncate(0); err != nil {
                return err
            }
            if err := file.Sync(); err != nil {
                return err
            }
        }
    }
    return nil
}

func scanWAL(data []byte) (int64, bool) {
    offset := int64(0)
    for offset < int64(len(data)) {
        remaining := int64(len(data)) - offset
        if remaining < walHeaderSize || !bytes.Equal(data[offset:offset+4], walMagic) {
            return offset, true
        }
        length := int64(binary.BigEndian.Uint32(data[offset+4 : offset+8]))
        if length <= 0 || length > defaultMaxBytes || remaining < walHeaderSize+length {
            return offset, true
        }
        end := offset + walHeaderSize + length
        checksum := binary.BigEndian.Uint32(data[offset+8 : offset+12])
        if crc32.ChecksumIEEE(data[offset+walHeaderSize:end]) != checksum {
            return offset, true
        }
        offset = end
    }
    return offset, false
}
