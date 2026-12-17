package server

// #844: durable idempotent attempt journal — settlement is fsynced to a
// local JSONL file BEFORE publication (cost ledger), and a restart between
// the two replays the pending record instead of losing or double-counting
// exact usage. Incomplete streams record zero-billable partials so physical
// truncation is never presented as exact billing.

import (
    "context"
    "encoding/json"
    "os"
    "strings"
    "testing"

    "github.com/fusion-gateway/fusion-gateway/internal/attemptjournal"
    "github.com/fusion-gateway/fusion-gateway/internal/cost"
    "github.com/fusion-gateway/fusion-gateway/internal/middleware"
    "github.com/fusion-gateway/fusion-gateway/internal/store"
)

func journal844Ctx(entryID string) context.Context {
    ctx := context.Background()
    return context.WithValue(ctx, middleware.RequestLogKey, &store.RequestLog{ID: entryID})
}

func journal844Records(t *testing.T, path string) []attemptjournal.Record {
    t.Helper()
    blob, err := os.ReadFile(path)
    if err != nil {
        t.Fatal(err)
    }
    var recs []attemptjournal.Record
    for _, line := range strings.Split(strings.TrimSpace(string(blob)), "\n") {
        if line == "" {
            continue
        }
        var rec attemptjournal.Record
        if err := json.Unmarshal([]byte(line), &rec); err != nil {
            t.Fatalf("journal line unparseable: %v (%s)", err, line)
        }
        recs = append(recs, rec)
    }
    return recs
}

func Test844_SettleBeforePublicationThenMarkPublished(t *testing.T) {
    s := newTestServerR2()
    defer s.cache.Close()
    s.costTracker = cost.NewTracker(100)
    path := t.TempDir() + "/attempts-test.jsonl"
    j, err := attemptjournal.Open(path, 1<<20)
    if err != nil {
        t.Fatal(err)
    }
    defer j.Close()
    s.attemptJournal = j

    ctx := journal844Ctx("req-844-a")
    s.recordAndCharge(ctx, "fusion-mlx", "qwen2.5-7b", 25, 8)

    recs := journal844Records(t, path)
    settled := false
    published := false
    for _, rec := range recs {
        if rec.ClientRequestID != "req-844-a" {
            continue
        }
        if rec.State == attemptjournal.StatePending && rec.Usage.PromptTokens == 25 && rec.Usage.CompletionTokens == 8 {
            settled = true
        }
        if rec.State == attemptjournal.StatePublished {
            published = true
        }
    }
    if !settled {
        t.Fatalf("settled usage not fsynced before publication: %+v", recs)
    }
    if !published {
        t.Fatalf("publication marker missing after recordAndCharge: %+v", recs)
    }
    if unpublished := j.Unpublished(); len(unpublished) != 0 {
        t.Fatalf("published attempt still reported unpublished: %+v", unpublished)
    }
}

func Test844_RestartBeforePublicationRecoversPendingUsage(t *testing.T) {
    path := t.TempDir() + "/attempts.jsonl"
    j, err := attemptjournal.Open(path, 1<<20)
    if err != nil {
        t.Fatal(err)
    }
    // Crash window: usage settled on disk, publication never happened.
    if err := j.CommitSettled(attemptjournal.Record{
        ClientRequestID: "req-844-b", UpstreamAttemptID: "fusion-mlx",
        State: attemptjournal.StatePending, Backend: "fusion-mlx", Model: "qwen2.5-7b",
        Usage: attemptjournal.Usage{PromptTokens: 40, CompletionTokens: 12},
    }); err != nil {
        t.Fatal(err)
    }
    _ = j.Close()

    s := newTestServerR2()
    defer s.cache.Close()
    s.costTracker = cost.NewTracker(100)
    j2, err := attemptjournal.Open(path, 1<<20)
    if err != nil {
        t.Fatal(err)
    }
    defer j2.Close()
    s.attemptJournal = j2
    if err := s.recoverAttemptJournal(); err != nil {
        t.Fatalf("recover failed: %v", err)
    }
    kb := s.costTracker.SummaryByKey("attempt-journal-recovered")
    if kb.TotalTokens != 52 {
        t.Fatalf("recovered usage not published: total=%d want 52", kb.TotalTokens)
    }
    if unpublished := j2.Unpublished(); len(unpublished) != 0 {
        t.Fatalf("recovered record not marked published: %+v", unpublished)
    }
}

func Test844_IncompleteStreamCommitsZeroBillablePartial(t *testing.T) {
    s := newTestServerR2()
    defer s.cache.Close()
    path := t.TempDir() + "/attempts-test.jsonl"
    j, err := attemptjournal.Open(path, 1<<20)
    if err != nil {
        t.Fatal(err)
    }
    defer j.Close()
    s.attemptJournal = j

    ctx := journal844Ctx("req-844-c")
    s.commitIncompleteAttempt(ctx, "fusion-mlx", "qwen2.5-7b", 30, 3, "incomplete")

    incomplete := j.Incomplete()
    if len(incomplete) != 1 {
        t.Fatalf("expected exactly one incomplete record: %+v", incomplete)
    }
    rec := incomplete[0]
    if rec.ClientRequestID != "req-844-c" || rec.Backend != "fusion-mlx" || rec.Reason != "incomplete" {
        t.Fatalf("incomplete record identity wrong: %+v", rec)
    }
    if rec.Billable.PromptTokens != 0 || rec.Billable.CompletionTokens != 0 {
        t.Fatalf("incomplete partial must carry zero billable usage: %+v", rec)
    }
    if rec.Usage.PromptTokens != 30 || rec.Usage.CompletionTokens != 3 {
        t.Fatalf("physical partial usage not preserved: %+v", rec)
    }

    // The subsequent recordAndCharge on the same request must NOT settle
    // over the incomplete record — truncation is not exact usage. The
    // handler marks the context after commitIncompleteAttempt (chat_handlers
    // incomplete branch); mirror it here.
    s.costTracker = cost.NewTracker(100)
    markedCtx := context.WithValue(ctx, attemptJournalIncompleteKey{}, true)
    s.recordAndCharge(markedCtx, "fusion-mlx", "qwen2.5-7b", 30, 3)
    if got := j.Incomplete(); len(got) != 1 {
        t.Fatalf("recordAndCharge overwrote incomplete record: %+v", got)
    }
    if got := j.Unpublished(); len(got) != 0 {
        t.Fatalf("incomplete attempt settled as pending: %+v", got)
    }
}
