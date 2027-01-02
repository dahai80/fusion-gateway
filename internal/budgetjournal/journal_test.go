package budgetjournal

import (
    "os"
    "path/filepath"
    "testing"
    "time"
)

func Test950_ReserveSettleRebuild(t *testing.T) {
    path := filepath.Join(t.TempDir(), "budget.jsonl")
    j, err := Open(path, 1<<20)
    if err != nil {
        t.Fatalf("open: %v", err)
    }
    if err := j.Append(Record{TaskID: "t1", AttemptID: "a1", Kind: KindReserve, Tokens: 500, Timestamp: time.Now()}); err != nil {
        t.Fatalf("reserve append: %v", err)
    }
    if err := j.Append(Record{TaskID: "t1", AttemptID: "a1", Kind: KindSettle, Tokens: 420, CostUSD: 0.01, Timestamp: time.Now()}); err != nil {
        t.Fatalf("settle append: %v", err)
    }
    e, ok := j.Entry("t1")
    if !ok {
        t.Fatal("entry missing")
    }
    if e.SettledTokens != 420 || e.SettledCost != 0.01 {
        t.Fatalf("settled = %d/%f, want 420/0.01", e.SettledTokens, e.SettledCost)
    }
    if len(e.Reservations) != 0 {
        t.Fatalf("settle must consume reservation, got %d", len(e.Reservations))
    }
    if err := j.Close(); err != nil {
        t.Fatalf("close: %v", err)
    }

    // Restart: replay rebuilds identical state.
    j2, err := Open(path, 1<<20)
    if err != nil {
        t.Fatalf("reopen: %v", err)
    }
    defer j2.Close()
    e2, ok := j2.Entry("t1")
    if !ok {
        t.Fatal("replayed entry missing")
    }
    if e2.SettledTokens != 420 || e2.SettledCost != 0.01 {
        t.Fatalf("replayed settled = %d/%f, want 420/0.01", e2.SettledTokens, e2.SettledCost)
    }
    if len(e2.Reservations) != 0 {
        t.Fatalf("replayed reservations = %d, want 0", len(e2.Reservations))
    }
}

func Test950_OpenReservationSurvivesRestart(t *testing.T) {
    path := filepath.Join(t.TempDir(), "budget.jsonl")
    j, err := Open(path, 1<<20)
    if err != nil {
        t.Fatalf("open: %v", err)
    }
    if err := j.Append(Record{TaskID: "t1", AttemptID: "a1", Kind: KindReserve, Tokens: 500, Timestamp: time.Now()}); err != nil {
        t.Fatalf("reserve: %v", err)
    }
    j.Close()

    j2, err := Open(path, 1<<20)
    if err != nil {
        t.Fatalf("reopen: %v", err)
    }
    defer j2.Close()
    e, ok := j2.Entry("t1")
    if !ok {
        t.Fatal("entry missing after restart")
    }
    r, ok := e.Reservations["a1"]
    if !ok || r.Tokens != 500 {
        t.Fatalf("open reservation lost after restart: %+v", r)
    }
}

func Test950_SettleIdempotentPerAttempt(t *testing.T) {
    j, err := Open(filepath.Join(t.TempDir(), "budget.jsonl"), 1<<20)
    if err != nil {
        t.Fatalf("open: %v", err)
    }
    defer j.Close()
    _ = j.Append(Record{TaskID: "t1", AttemptID: "a1", Kind: KindReserve, Tokens: 500, Timestamp: time.Now()})
    _ = j.Append(Record{TaskID: "t1", AttemptID: "a1", Kind: KindSettle, Tokens: 300, Timestamp: time.Now()})
    // Duplicate settle (retry replay) must not double-count.
    _ = j.Append(Record{TaskID: "t1", AttemptID: "a1", Kind: KindSettle, Tokens: 300, Timestamp: time.Now()})
    e, _ := j.Entry("t1")
    if e.SettledTokens != 300 {
        t.Fatalf("duplicate settle double-counted: %d", e.SettledTokens)
    }
}

func Test950_ReleaseRemovesReservation(t *testing.T) {
    j, err := Open(filepath.Join(t.TempDir(), "budget.jsonl"), 1<<20)
    if err != nil {
        t.Fatalf("open: %v", err)
    }
    defer j.Close()
    _ = j.Append(Record{TaskID: "t1", AttemptID: "a1", Kind: KindReserve, Tokens: 500, Timestamp: time.Now()})
    _ = j.Append(Record{TaskID: "t1", AttemptID: "a1", Kind: KindRelease, Timestamp: time.Now()})
    e, _ := j.Entry("t1")
    if len(e.Reservations) != 0 {
        t.Fatalf("release did not remove reservation: %d", len(e.Reservations))
    }
    if e.SettledTokens != 0 {
        t.Fatalf("release must not touch settled: %d", e.SettledTokens)
    }
}

func Test950_ReReserveSameAttemptNoDoubleCount(t *testing.T) {
    j, err := Open(filepath.Join(t.TempDir(), "budget.jsonl"), 1<<20)
    if err != nil {
        t.Fatalf("open: %v", err)
    }
    defer j.Close()
    _ = j.Append(Record{TaskID: "t1", AttemptID: "a1", Kind: KindReserve, Tokens: 500, Timestamp: time.Now()})
    _ = j.Append(Record{TaskID: "t1", AttemptID: "a1", Kind: KindReserve, Tokens: 500, Timestamp: time.Now()})
    e, _ := j.Entry("t1")
    if len(e.Reservations) != 1 {
        t.Fatalf("re-reserve duplicated reservation: %d", len(e.Reservations))
    }
}

func Test950_TrailingCorruptLineKeepsPrefix(t *testing.T) {
    path := filepath.Join(t.TempDir(), "budget.jsonl")
    j, err := Open(path, 1<<20)
    if err != nil {
        t.Fatalf("open: %v", err)
    }
    _ = j.Append(Record{TaskID: "t1", AttemptID: "a1", Kind: KindSettle, Tokens: 100, Timestamp: time.Now()})
    j.Close()

    f, err := openAppend(path)
    if err != nil {
        t.Fatalf("append open: %v", err)
    }
    if _, err := f.WriteString("{\"task_id\":\"t2\",\"kind\":\"set\"}\n{\"task_id\":"); err != nil {
        t.Fatalf("write: %v", err)
    }
    f.Close()

    j2, err := Open(path, 1<<20)
    if err != nil {
        t.Fatalf("reopen: %v", err)
    }
    defer j2.Close()
    if e, ok := j2.Entry("t1"); !ok || e.SettledTokens != 100 {
        t.Fatalf("valid prefix lost: ok=%v entry=%+v", ok, e)
    }
    if _, ok := j2.Entry("t2"); ok {
        t.Fatal("corrupt record must not enter state")
    }
}

func Test950_CompactionRewritesState(t *testing.T) {
    path := filepath.Join(t.TempDir(), "budget.jsonl")
    j, err := Open(path, 1<<20)
    if err != nil {
        t.Fatalf("open: %v", err)
    }
    for i := 0; i < 50; i++ {
        _ = j.Append(Record{TaskID: "t1", AttemptID: "a1", Kind: KindReserve, Tokens: 500, Timestamp: time.Now()})
        _ = j.Append(Record{TaskID: "t1", AttemptID: "a1", Kind: KindRelease, Timestamp: time.Now()})
    }
    _ = j.Append(Record{TaskID: "t1", AttemptID: "a2", Kind: KindSettle, Tokens: 700, CostUSD: 0.02, Timestamp: time.Now()})
    if err := j.compactIfNeeded(); err != nil {
        t.Fatalf("compact: %v", err)
    }
    e, ok := j.Entry("t1")
    if !ok {
        t.Fatal("post-compact entry missing")
    }
    if len(e.Reservations) != 0 || e.SettledTokens != 700 || e.SettledCost != 0.02 {
        t.Fatalf("post-compact state wrong: %+v", e)
    }
    j.Close()

    j2, err := Open(path, 1<<20)
    if err != nil {
        t.Fatalf("reopen after compact: %v", err)
    }
    defer j2.Close()
    if _, ok := j2.Entry("t1"); !ok {
        t.Fatal("compacted state lost on replay")
    }
}

func Test950_CompactionDoesNotAliasLegacyAttempt(t *testing.T) {
    path := filepath.Join(t.TempDir(), "budget.jsonl")
    open := func() *Journal {
        t.Helper()
        j, err := Open(path, 1<<20)
        if err != nil {
            t.Fatal(err)
        }
        t.Cleanup(func() { _ = j.Close() })
        return j
    }
    appendRecord := func(j *Journal, rec Record) {
        t.Helper()
        if err := j.Append(rec); err != nil {
            t.Fatal(err)
        }
    }
    j := open()
    appendRecord(j, Record{TaskID: "t1", AttemptID: "first", Kind: KindSettle, Tokens: 10, CostUSD: 1})
    appendRecord(j, Record{TaskID: "t2", AttemptID: "second", Kind: KindSettle, Tokens: 7, CostUSD: 1})
    if err := j.compactIfNeeded(); err != nil {
        t.Fatal(err)
    }
    if err := j.Close(); err != nil {
        t.Fatal(err)
    }
    j = open()
    appendRecord(j, Record{TaskID: "t1", AttemptID: "compact", Kind: KindReserve, Tokens: 20})
    settle := Record{TaskID: "t1", AttemptID: "compact", Kind: KindSettle, Tokens: 15, CostUSD: 2}
    appendRecord(j, settle)
    appendRecord(j, settle)
    assertBalance := func(j *Journal) {
        t.Helper()
        if e, ok := j.Entry("t1"); !ok || e.SettledTokens != 25 || e.SettledCost != 3 || len(e.Reservations) != 0 {
            t.Errorf("the new legacy attempt did not settle exactly once: %+v", e)
        }
        if e, ok := j.Entry("t2"); !ok || e.SettledTokens != 7 || e.SettledCost != 1 {
            t.Errorf("the other task's compacted balance was lost: %+v", e)
        }
    }
    assertBalance(j)
    if err := j.Close(); err != nil {
        t.Fatal(err)
    }
    assertBalance(open())

    // Before task-scoping, the reader deduplicated settlements by attempt ID alone.
    blob, err := os.ReadFile(path)
    if err != nil {
        t.Fatal(err)
    }
    records, tail := parseLines(blob)
    if len(tail) > 0 {
        t.Fatal("expected valid journal records")
    }
    rolledBack := make(map[string]int64)
    seen := make(map[string]bool)
    for _, rec := range records {
        if rec.Kind == KindSettle && !seen[rec.AttemptID] {
            rolledBack[rec.TaskID] += rec.Tokens
            seen[rec.AttemptID] = true
        }
    }
    if rolledBack["t1"] != 25 || rolledBack["t2"] != 7 {
        t.Errorf("rollback reader would lose compacted balances: %+v", rolledBack)
    }
}

func Test950_TildePathExpanded(t *testing.T) {
    home := t.TempDir()
    t.Setenv("HOME", home)
    j, err := Open("~/fusion-data/budget_journal.jsonl", 1<<20)
    if err != nil {
        t.Fatalf("open with tilde path: %v", err)
    }
    defer j.Close()
    if err := j.Append(Record{TaskID: "t1", AttemptID: "a1", Kind: KindSettle, Tokens: 5, Timestamp: time.Now()}); err != nil {
        t.Fatalf("append: %v", err)
    }
    if _, err := os.Stat(filepath.Join(home, "fusion-data", "budget_journal.jsonl")); err != nil {
        t.Fatalf("journal must live under the expanded home dir: %v", err)
    }
}
