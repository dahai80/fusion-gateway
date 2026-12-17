package attemptjournal

import (
    "encoding/json"
    "fmt"
    "os"
    "path/filepath"
    "strings"
    "testing"
)

func openTestJournal(t *testing.T, name string) string {
    t.Helper()
    return filepath.Join(t.TempDir(), name)
}

func Test844_CommitSettledIsFsyncedAndIdempotent(t *testing.T) {
    path := openTestJournal(t, "attempts.jsonl")
    j, err := Open(path, 1<<20)
    if err != nil {
        t.Fatal(err)
    }
    rec := Record{
        ClientRequestID: "req-1", UpstreamAttemptID: "attempt-1",
        State: StatePending, Backend: "fusion-mlx", Model: "test-model",
        Usage: Usage{PromptTokens: 12, CachedTokens: 4, CompletionTokens: 8},
    }
    if err := j.CommitSettled(rec); err != nil {
        t.Fatal(err)
    }
    if err := j.CommitSettled(rec); err != nil {
        t.Fatal(err)
    }
    if err := j.Close(); err != nil {
        t.Fatal(err)
    }
    blob, err := os.ReadFile(path)
    if err != nil {
        t.Fatal(err)
    }
    lines := nonEmptyLines(string(blob))
    if len(lines) != 1 {
        t.Fatalf("duplicate settlement appended: %d records", len(lines))
    }
    var saved Record
    if err := json.Unmarshal([]byte(lines[0]), &saved); err != nil {
        t.Fatal(err)
    }
    if saved.Usage != rec.Usage || saved.State != StatePending {
        t.Fatalf("settled record corrupted: %+v", saved)
    }
}

func Test844_PublicationMarkerSettlesExactlyOnce(t *testing.T) {
    path := openTestJournal(t, "attempts.jsonl")
    j, err := Open(path, 1<<20)
    if err != nil {
        t.Fatal(err)
    }
    key := Key("req-1", "attempt-1")
    if err := j.CommitSettled(Record{ClientRequestID: "req-1", UpstreamAttemptID: "attempt-1", State: StatePending}); err != nil {
        t.Fatal(err)
    }
    if err := j.MarkPublished(key); err != nil {
        t.Fatal(err)
    }
    if err := j.MarkPublished(key); err != nil {
        t.Fatal(err)
    }
    if unpublished := j.Unpublished(); len(unpublished) != 0 {
        t.Fatalf("published record still unpublished: %+v", unpublished)
    }
    _ = j.Close()
    reopened, err := Open(path, 1<<20)
    if err != nil {
        t.Fatal(err)
    }
    defer reopened.Close()
    if unpublished := reopened.Unpublished(); len(unpublished) != 0 {
        t.Fatalf("restart resurrected published record: %+v", unpublished)
    }
}

func Test844_RestartBeforePublicationRecoversPendingRecord(t *testing.T) {
    path := openTestJournal(t, "attempts.jsonl")
    j, err := Open(path, 1<<20)
    if err != nil {
        t.Fatal(err)
    }
    if err := j.CommitSettled(Record{
        ClientRequestID: "req-1", UpstreamAttemptID: "attempt-1", State: StatePending,
        Backend: "fusion-mlx", Model: "test-model",
        Usage: Usage{PromptTokens: 10, CachedTokens: 2, CompletionTokens: 5},
    }); err != nil {
        t.Fatal(err)
    }
    // Simulated crash: no MarkPublished, no graceful flush beyond fsync'd append.
    _ = j.Close()

    recovered, err := Open(path, 1<<20)
    if err != nil {
        t.Fatal(err)
    }
    defer recovered.Close()
    pending := recovered.Unpublished()
    if len(pending) != 1 || pending[0].Usage.CompletionTokens != 5 {
        t.Fatalf("restart lost committed-but-unpublished usage: %+v", pending)
    }
    published := 0
    if err := recovered.Recover(func(rec Record) error {
        published++
        return nil
    }); err != nil {
        t.Fatal(err)
    }
    if published != 1 {
        t.Fatalf("recovery published %d records", published)
    }
    if left := recovered.Unpublished(); len(left) != 0 {
        t.Fatalf("recovery left records unpublished: %+v", left)
    }
}

func Test844_IncompleteThenReconcileReplacesBillableUsage(t *testing.T) {
    path := openTestJournal(t, "attempts.jsonl")
    j, err := Open(path, 1<<20)
    if err != nil {
        t.Fatal(err)
    }
    key := Key("req-2", "attempt-1")
    if err := j.CommitIncomplete(key, Usage{PromptTokens: 9, CompletionTokens: 3}, "fusion-mlx", "qwen2.5-7b", "client_disconnected"); err != nil {
        t.Fatal(err)
    }
    incomplete := j.Incomplete()
    if len(incomplete) != 1 || incomplete[0].State != StateIncomplete || incomplete[0].Reason != "client_disconnected" {
        t.Fatalf("incomplete record missing: %+v", incomplete)
    }
    if incomplete[0].Billable.CompletionTokens != 0 {
        t.Fatalf("partial physical usage must not be billable before reconciliation: %+v", incomplete[0])
    }
    if err := j.MarkReconciled(key, Usage{PromptTokens: 9, CachedTokens: 1, CompletionTokens: 40}); err != nil {
        t.Fatal(err)
    }
    if left := j.Incomplete(); len(left) != 0 {
        t.Fatalf("reconciled record still incomplete: %+v", left)
    }
    _ = j.Close()
    reopened, err := Open(path, 1<<20)
    if err != nil {
        t.Fatal(err)
    }
    defer reopened.Close()
    reconciled := reopened.reconciledSnapshot()
    if len(reconciled) != 1 || reconciled[0].Usage.CompletionTokens != 40 || reconciled[0].State != StateReconciled {
        t.Fatalf("reconciled usage not durable: %+v", reconciled)
    }
}

func Test844_OutOfOrderAndDuplicateSettlementKeepsFirstExactUsage(t *testing.T) {
    path := openTestJournal(t, "attempts.jsonl")
    j, err := Open(path, 1<<20)
    if err != nil {
        t.Fatal(err)
    }
    key := Key("req-3", "attempt-1")
    if err := j.CommitIncomplete(key, Usage{PromptTokens: 5, CompletionTokens: 1}, "fusion-mlx", "qwen2.5-7b", "stream_truncated"); err != nil {
        t.Fatal(err)
    }
    if err := j.CommitSettled(Record{ClientRequestID: "req-3", UpstreamAttemptID: "attempt-1", State: StatePending, Usage: Usage{CompletionTokens: 7}}); err != nil {
        t.Fatal(err)
    }
    settled := j.Unpublished()
    if len(settled) != 1 || settled[0].Usage.CompletionTokens != 7 {
        t.Fatalf("late exact settlement did not supersede incomplete: %+v", settled)
    }
    if err := j.MarkReconciled(key, Usage{CompletionTokens: 99}); err != nil {
        t.Fatalf("reconcile after exact settlement must be a no-op, got %v", err)
    }
    if got := j.Incomplete(); len(got) != 0 {
        t.Fatalf("stale reconcile resurrected incomplete: %+v", got)
    }
    _ = j.Close()
}

func Test844_JournalCompactsWhenOverMaxBytes(t *testing.T) {
    path := openTestJournal(t, "attempts.jsonl")
    j, err := Open(path, 512)
    if err != nil {
        t.Fatal(err)
    }
    for i := 0; i < 40; i++ {
        rec := Record{
            ClientRequestID: fmt.Sprintf("req-%d", i), UpstreamAttemptID: "attempt-1",
            State: StatePending, Backend: "fusion-mlx", Model: "m",
            Usage: Usage{PromptTokens: 100, CompletionTokens: 200},
        }
        if err := j.CommitSettled(rec); err != nil {
            t.Fatal(err)
        }
        if err := j.MarkPublished(Key(rec.ClientRequestID, rec.UpstreamAttemptID)); err != nil {
            t.Fatal(err)
        }
    }
    stat, err := os.Stat(path)
    if err != nil {
        t.Fatal(err)
    }
    if stat.Size() > 4096 {
        t.Fatalf("journal did not compact: %d bytes", stat.Size())
    }
    if got := len(j.Unpublished()); got != 0 {
        t.Fatalf("compaction changed settlement state: %d", got)
    }
    _ = j.Close()
    reopened, err := Open(path, 512)
    if err != nil {
        t.Fatal(err)
    }
    defer reopened.Close()
    if got := len(reconciledSnapshotFor(reopened)); got != 0 {
        t.Fatalf("compaction resurrected records: %+v", reconciledSnapshotFor(reopened))
    }
}

func Test844_CorruptTailIsQuarantinedAndValidPrefixLoads(t *testing.T) {
    path := openTestJournal(t, "attempts.jsonl")
    good := `{"client_request_id":"req-1","upstream_attempt_id":"a1","state":"pending","usage":{"prompt_tokens":3,"completion_tokens":4}}`
    if err := os.WriteFile(path, []byte(good+"\n"+`{"client_request_id":`), 0o600); err != nil {
        t.Fatal(err)
    }
    j, err := Open(path, 1<<20)
    if err != nil {
        t.Fatal(err)
    }
    defer j.Close()
    pending := j.Unpublished()
    if len(pending) != 1 || pending[0].ClientRequestID != "req-1" {
        t.Fatalf("valid prefix lost to corrupt tail: %+v", pending)
    }
    if _, err := os.Stat(path + ".corrupt"); err != nil {
        t.Fatalf("corrupt tail not quarantined: %v", err)
    }
}

func nonEmptyLines(s string) []string {
    var out []string
    for _, line := range strings.Split(s, "\n") {
        if strings.TrimSpace(line) != "" {
            out = append(out, line)
        }
    }
    return out
}

func reconciledSnapshotFor(j *Journal) []Record { return j.reconciledSnapshot() }
