package pg

import (
    "context"
    "errors"
    "strings"
    "testing"
    "time"

    "github.com/google/uuid"
    "github.com/jackc/pgx/v5"
    "github.com/jackc/pgx/v5/pgconn"

    "github.com/fusion-gateway/fusion-gateway/internal/persist"
    "github.com/fusion-gateway/fusion-gateway/internal/store"
)

type persistedLogRow struct {
    id uuid.UUID
    ts time.Time
}

type commitOutcomePool struct {
    fakePool
    persisted map[persistedLogRow]bool
    commitErr error
    queries   int
    writes    int
    queryErr  error
    copyErr   error
    copyErrs  []error
    copiedIDs []string
    visibleRows []persistedLogRow
}

func (p *commitOutcomePool) Begin(ctx context.Context) (pgx.Tx, error) {
    p.writes++
    return &commitOutcomeTx{pool: p}, nil
}

func (p *commitOutcomePool) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
    p.queries++
    if p.queryErr != nil {
        return nil, p.queryErr
    }
    ids := args[0].([]uuid.UUID)
    requested := make(map[uuid.UUID]bool, len(ids))
    for _, id := range ids {
        requested[id] = true
    }
    rows := make([][]any, 0)
    for _, row := range p.visibleRows {
        if requested[row.id] {
            rows = append(rows, []any{row.id, row.ts})
        }
    }
    return &commitOutcomeRows{rows: rows}, nil
}

func (p *commitOutcomePool) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
    return pgconn.CommandTag{}, nil
}

func (p *commitOutcomePool) Ping(ctx context.Context) error { return nil }
func (p *commitOutcomePool) Close()                         {}

type commitOutcomeRows struct {
    pgx.Rows
    rows [][]any
}

func (r *commitOutcomeRows) Next() bool { return len(r.rows) > 0 }
func (r *commitOutcomeRows) Scan(dest ...any) error {
    row := r.rows[0]
    r.rows = r.rows[1:]
    *(dest[0].(*uuid.UUID)) = row[0].(uuid.UUID)
    *(dest[1].(*time.Time)) = row[1].(time.Time)
    return nil
}
func (r *commitOutcomeRows) Close()     {}
func (r *commitOutcomeRows) Err() error { return nil }

type commitOutcomeTx struct {
    fakeTx
    pool *commitOutcomePool
    rows []persistedLogRow
}

func (tx *commitOutcomeTx) Commit(ctx context.Context) error {
    if tx.pool.commitErr != nil {
        tx.pool.visibleRows = nil
        for _, row := range tx.rows {
            row.ts = row.ts.UTC().Truncate(time.Microsecond)
            tx.pool.visibleRows = append(tx.pool.visibleRows, row)
        }
    } else {
        for _, row := range tx.rows {
            tx.pool.persisted[row] = true
        }
    }
    return tx.pool.commitErr
}

func (tx *commitOutcomeTx) CopyFrom(ctx context.Context, table pgx.Identifier, columns []string, source pgx.CopyFromSource) (int64, error) {
    if tx.pool.copyErr != nil {
        return 0, tx.pool.copyErr
    }
    if len(tx.pool.copyErrs) > 0 {
        err := tx.pool.copyErrs[0]
        tx.pool.copyErrs = tx.pool.copyErrs[1:]
        if err != nil {
            return 0, err
        }
    }
    if len(table) != 1 || table[0] != "fg_request_logs" {
        return 0, nil
    }
    var copied int64
    for source.Next() {
        values, err := source.Values()
        if err != nil {
            return copied, err
        }
        key := persistedLogRow{id: values[0].(uuid.UUID), ts: values[1].(time.Time)}
        if tx.pool.persisted[key] {
            return copied, errors.New("duplicate key value violates unique constraint")
        }
        tx.rows = append(tx.rows, key)
        tx.pool.copiedIDs = append(tx.pool.copiedIDs, values[2].(string))
        copied++
    }
    return copied, source.Err()
}

func persistedTestEntry(id uuid.UUID, ts time.Time) *persist.Entry {
    return &persist.Entry{Log: store.RequestLog{
        RequestID: id.String(),
        Timestamp: ts,
        Model:     "test-model",
    }}
}

func TestSinkFinalDrainCommittedThenCanceledSkipsDuplicate(t *testing.T) {
    id := uuid.New()
    ts := time.Date(2026, time.December, 18, 8, 0, 0, 123456789, time.FixedZone("UTC+8", 8*60*60))
    pool := &commitOutcomePool{persisted: map[persistedLogRow]bool{}}
    writer := &copyWriter{pool: pool}
    batch := []*persist.Entry{persistedTestEntry(id, ts)}

    pool.commitErr = context.Canceled
    if err := writer.WriteBatch(context.Background(), batch); !errors.Is(err, context.Canceled) {
        t.Fatalf("simulate an ambiguous commit: %v", err)
    }
    pool.commitErr = nil
    sink := newSinkWithWriter(testCfg(4, 4, 60_000), writer)
    sink.finalDrain(batch)

    if pool.writes != 1 {
        t.Fatalf("final drain must not write an already committed batch, got %d writes", pool.writes)
    }
    if pool.queries != 1 {
        t.Fatalf("final drain must reconcile committed rows once, got %d queries", pool.queries)
    }
}

func TestSinkFinalDrainCommittedThenCanceledWritesOnlyPending(t *testing.T) {
    committedID := uuid.New()
    pendingID := uuid.New()
    ts := time.Now().UTC()
    pool := &commitOutcomePool{persisted: map[persistedLogRow]bool{}}
    writer := &copyWriter{pool: pool}
    committed := persistedTestEntry(committedID, ts)
    pending := persistedTestEntry(pendingID, ts)

    pool.commitErr = context.Canceled
    if err := writer.WriteBatch(context.Background(), []*persist.Entry{committed}); !errors.Is(err, context.Canceled) {
        t.Fatalf("simulate an ambiguous commit: %v", err)
    }
    pool.commitErr = nil
    sink := newSinkWithWriter(testCfg(4, 4, 60_000), writer)
    sink.finalDrain([]*persist.Entry{committed, pending})

    if pool.writes != 2 {
        t.Fatalf("final drain must write only the missing row, got %d writes", pool.writes)
    }
    if !pool.persisted[persistedLogRow{id: pendingID, ts: ts}] {
        t.Fatal("final drain must preserve the pending row")
    }
    if len(pool.copiedIDs) != 2 || pool.copiedIDs[1] != pendingID.String() {
        t.Fatalf("final drain copied request ids %v, want the committed row followed by only the pending row", pool.copiedIDs)
    }
}

func TestSinkFinalDrainReconciliationFailureRemainsVisible(t *testing.T) {
    id := uuid.New()
    ts := time.Now().UTC()
    pool := &commitOutcomePool{
        persisted: map[persistedLogRow]bool{{id: id, ts: ts}: true},
        queryErr:  errors.New("database unavailable"),
    }
    writer := &copyWriter{pool: pool}
    sink := newSinkWithWriter(testCfg(4, 4, 60_000), writer)
    sink.finalDrain([]*persist.Entry{persistedTestEntry(id, ts)})

    if pool.queries != 1 {
        t.Fatalf("expected one failed reconciliation query, got %d", pool.queries)
    }
    if pool.writes != 1 {
        t.Fatalf("reconciliation failure must not be reported as a skipped write, got %d writes", pool.writes)
    }
    _, written, _ := sink.Stats()
    if written != 0 {
        t.Fatalf("failed final drain must not increment written rows, got %d", written)
    }
}

func TestSinkFinalDrainReconciliationTimeoutLeavesWriteBudget(t *testing.T) {
    entry := persistedTestEntry(uuid.New(), time.Now().UTC())
    writer := &drainTimeoutWriter{entry: entry}
    sink := newSinkWithWriter(testCfg(4, 4, 60_000), writer)

    sink.finalDrain([]*persist.Entry{entry})

    if !writer.wrote {
        t.Fatal("reconciliation must not consume the final write budget")
    }
    if writer.writeBudget < 9*time.Second {
        t.Fatalf("final write needs a fresh timeout, got %s", writer.writeBudget)
    }
}

type drainTimeoutWriter struct {
    entry       *persist.Entry
    wrote       bool
    writeBudget time.Duration
}

func (w *drainTimeoutWriter) reconcileCommittedRows(ctx context.Context, entries []*persist.Entry) ([]*persist.Entry, error) {
    <-ctx.Done()
    return entries, ctx.Err()
}

func (w *drainTimeoutWriter) WriteBatch(ctx context.Context, entries []*persist.Entry) error {
    deadline, ok := ctx.Deadline()
    if !ok {
        return errors.New("final write has no timeout")
    }
    w.writeBudget = time.Until(deadline)
    w.wrote = true
    return nil
}

func (w *drainTimeoutWriter) Ping(context.Context) error { return nil }
func (w *drainTimeoutWriter) Close()                     {}

func TestWriteBatchCanceledCopyDoesNotIsolateRows(t *testing.T) {
    ctx, cancel := context.WithCancel(context.Background())
    cancel()
    pool := &commitOutcomePool{persisted: map[persistedLogRow]bool{}, copyErr: context.Canceled}
    writer := &copyWriter{pool: pool}
    entry := persistedTestEntry(uuid.New(), time.Now().UTC())
    entry.ReqBody = []byte(`{"prompt":"test"}`)

    err := writer.WriteBatch(ctx, []*persist.Entry{entry})
    if !errors.Is(err, context.Canceled) {
        t.Fatalf("canceled copy must return cancellation, got %v", err)
    }
    if strings.Contains(err.Error(), "begin isolation") {
        t.Fatalf("canceled copy must not start per-row isolation, got %v", err)
    }
    if pool.writes != 1 {
        t.Fatalf("canceled copy must preserve the original transaction attempt, got %d writes", pool.writes)
    }
}

func TestWriteBatchPayloadDataErrorStillIsolatesRows(t *testing.T) {
    pool := &commitOutcomePool{
        persisted: map[persistedLogRow]bool{},
        copyErrs:  []error{errors.New("invalid payload"), nil},
    }
    writer := &copyWriter{pool: pool}
    entry := persistedTestEntry(uuid.New(), time.Now().UTC())
    entry.ReqBody = []byte(`{"prompt":"test"}`)

    if err := writer.WriteBatch(context.Background(), []*persist.Entry{entry}); err != nil {
        t.Fatalf("one payload data error must preserve the request log: %v", err)
    }
    if pool.writes != 2 {
        t.Fatalf("payload data error must open one isolation transaction, got %d writes", pool.writes)
    }
}

func TestWriteBatchStabilizesFallbackIdentity(t *testing.T) {
    pool := &commitOutcomePool{persisted: map[persistedLogRow]bool{}}
    writer := &copyWriter{pool: pool}
    entry := &persist.Entry{Log: store.RequestLog{
        ID:        "log-42",
        RequestID: "request-42",
    }}

    for i := 0; i < 2; i++ {
        if err := writer.WriteBatch(context.Background(), []*persist.Entry{entry}); err != nil {
            if i == 0 || !strings.Contains(err.Error(), "duplicate key") {
                t.Fatalf("write %d must establish a stable identity before duplicate detection: %v", i, err)
            }
        }
    }
    if pool.writes != 2 {
        t.Fatalf("stable identity must permit an observable duplicate retry, got %d writes", pool.writes)
    }
    if entry.Log.Timestamp.IsZero() {
        t.Fatal("write must stamp a stable fallback timestamp")
    }
    if _, err := uuid.Parse(entry.Log.ID); err != nil {
        t.Fatalf("write must stamp a stable fallback uuid, got %q", entry.Log.ID)
    }
}
