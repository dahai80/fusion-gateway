package cost

import "testing"

// gateway#790: the same idempotency key with the same usage is a duplicate
// delivery — accounted once, and the replay returns 0 so the caller's quota
// deduction skips it too.
func TestTaskIdempotencyDuplicateAccountedOnce(t *testing.T) {
    tr := NewTracker(100)
    task := &TaskContext{WorkItemID: "WI-1", AttemptID: "a1"}
    first := tr.RecordWithTask("k", "local", "m", 100, 50, nil, task, "idem-1")
    _ = first // billed amount depends on the pricing table; dedup is the assert below
    second := tr.RecordWithTask("k", "local", "m", 100, 50, nil, task, "idem-1")
    if second != 0 {
        t.Fatalf("duplicate delivery must return 0, got %f", second)
    }
    s := tr.Summary()
    if s.TotalRequests != 1 {
        t.Fatalf("accounted once, got %d records", s.TotalRequests)
    }
    if s.TaskDuplicates != 1 {
        t.Fatalf("duplicates = %d, want 1", s.TaskDuplicates)
    }
}

// gateway#790: the same idempotency key with DIFFERENT usage is a ledger
// conflict — quarantined with an alert, never silently merged.
func TestTaskIdempotencyConflictQuarantined(t *testing.T) {
    tr := NewTracker(100)
    tr.RecordWithTask("k", "local", "m", 100, 50, nil, nil, "idem-2")
    got := tr.RecordWithTask("k", "local", "m", 999, 999, nil, nil, "idem-2")
    if got != 0 {
        t.Fatalf("conflicting delivery must not bill, got %f", got)
    }
    s := tr.Summary()
    if s.TotalRequests != 1 || s.TaskQuarantined != 1 {
        t.Fatalf("ledger=%d quarantined=%d, want 1/1", s.TotalRequests, s.TaskQuarantined)
    }
}

// gateway#790: requests without task context are countable (unattributed
// bucket) and never guessed.
func TestTaskAttributionCounts(t *testing.T) {
    tr := NewTracker(100)
    tr.RecordWithTask("k", "local", "m", 10, 10, nil, &TaskContext{WorkItemID: "WI-2"}, "")
    tr.RecordWithTask("k", "local", "m", 10, 10, nil, nil, "")
    s := tr.Summary()
    if s.TaskAttributed != 1 || s.TaskUnattributed != 1 {
        t.Fatalf("attributed=%d unattributed=%d, want 1/1", s.TaskAttributed, s.TaskUnattributed)
    }
}

// gateway#790: an untrusted caller's idempotency key must never enter the
// dedup window — but that gate lives in the server layer; here we pin that
// an empty idem key never dedups (two identical no-key calls both account).
func TestNoIdemKeyNeverDedups(t *testing.T) {
    tr := NewTracker(100)
    tr.RecordWithTask("k", "local", "m", 10, 5, nil, nil, "")
    tr.RecordWithTask("k", "local", "m", 10, 5, nil, nil, "")
    if s := tr.Summary(); s.TotalRequests != 2 {
        t.Fatalf("no-key calls must both account, got %d", s.TotalRequests)
    }
}
