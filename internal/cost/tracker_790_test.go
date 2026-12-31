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

func TestFP002TaskIdempotencyScopesWorkItemsAndDetectsBackendConflicts(t *testing.T) {
    tr := NewTracker(100)
    first := &TaskContext{WorkItemID: "work-1", AttemptID: "attempt-1"}
    second := &TaskContext{WorkItemID: "work-2", AttemptID: "attempt-1"}
    tr.RecordWithTask("worker", "backend-a", "m", 8, 3, nil, first, "same")
    tr.RecordWithTask("worker", "backend-a", "m", 8, 3, nil, second, "same")
    tr.RecordWithTask("worker", "backend-b", "m", 8, 3, nil, first, "same")
    if s := tr.Summary(); s.TotalRequests != 2 || s.TaskQuarantined != 1 {
        t.Fatalf("want 2 independent settlements and 1 conflicting backend, got %+v", s)
    }
}

func TestFP002SettlementNamespaceAndReplayPayload(t *testing.T) {
    tr := NewTracker(100)
    base := TaskContext{Schema: "task.identity.v1", OrganizationID: "org-1", TaskID: "task-1", WorkItemID: "work-1", AttemptID: "attempt-1", RequestID: "transport-1", TraceID: "trace-1"}
    settle := func(key string, task TaskContext, cached int) SettlementOutcome {
        return tr.AdmitTaskSettlement(key, "local", "m", 10, 2, cached, &task, "same-key")
    }
    otherOrg := base
    otherOrg.OrganizationID = "org-2"
    otherTask := base
    otherTask.TaskID = "task-2"
    replay := base
    replay.RequestID = "transport-2"
    for _, tc := range []struct {
        name, key string
        task TaskContext
        cached int
        want SettlementOutcome
    }{
        {"first", "service", base, 2, SettlementAccepted},
        {"different tenant", "service", otherOrg, 2, SettlementAccepted},
        {"different task", "service", otherTask, 2, SettlementAccepted},
        {"same tenant and key after rotation", "rotated-service", replay, 2, SettlementDuplicate},
        {"conflicting cached split", "service", replay, 3, SettlementConflict},
    } {
        t.Run(tc.name, func(t *testing.T) {
            if got := settle(tc.key, tc.task, tc.cached); got != tc.want {
                t.Fatalf("outcome = %s, want %s", got, tc.want)
            }
        })
    }
}

// An empty logical key never deduplicates unattributed usage.
func TestNoIdemKeyNeverDedups(t *testing.T) {
    tr := NewTracker(100)
    tr.RecordWithTask("k", "local", "m", 10, 5, nil, nil, "")
    tr.RecordWithTask("k", "local", "m", 10, 5, nil, nil, "")
    if s := tr.Summary(); s.TotalRequests != 2 {
        t.Fatalf("no-key calls must both account, got %d", s.TotalRequests)
    }
}
