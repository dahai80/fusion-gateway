package server

// #844: durable idempotent attempt journal wiring. Settlement is fsynced to
// the local JSONL journal BEFORE the cost-ledger publication, published
// records are marked after the ledger accepts them, and pending records left
// by a crash between the two are replayed on startup. Incomplete streams
// (upstream closed without a terminal chunk) record zero-billable partials
// so physical truncation is never published as exact usage.

import (
    "context"
    "log/slog"
    "path/filepath"

    "github.com/fusion-gateway/fusion-gateway/internal/attemptjournal"
    "github.com/fusion-gateway/fusion-gateway/internal/middleware"
)

// attemptJournalIncompleteKey marks a request context whose upstream attempt
// ended incomplete — recordAndCharge must not settle over the zero-billable
// partial already journaled for it.
type attemptJournalIncompleteKey struct{}

const attemptJournalRecoveredKeyName = "attempt-journal-recovered"

// openAttemptJournal builds the journal from config. Nil return = disabled
// (fail-closed off: no file, no hot-path fsync). The default path resolves
// under store.data_dir so all local state shares one directory.
func openAttemptJournal(dataDir, path string, maxBytes int64) (*attemptjournal.Journal, error) {
    if path == "" {
        path = filepath.Join(dataDir, "attempt-journal.jsonl")
    }
    if maxBytes <= 0 {
        maxBytes = 8 << 20
    }
    j, err := attemptjournal.Open(path, maxBytes)
    if err != nil {
        return nil, err
    }
    slog.Info("attempt journal wired (#844)", "path", path, "max_bytes", maxBytes)
    return j, nil
}

// journalKeyFor derives the journal idempotency key for one attempt: the
// request log id (unique per gateway request) plus the backend attempt id.
// Empty return = journaling skipped (disabled or unidentifiable request).
func (s *Server) journalKeyFor(ctx context.Context, backend string) string {
    if s.attemptJournal == nil {
        return ""
    }
    entry := middleware.GetRequestLog(ctx)
    if entry == nil || entry.ID == "" {
        return ""
    }
    return attemptjournal.Key(entry.ID, backend)
}

// commitIncompleteAttempt durably records a partially observed attempt with
// zero billable usage and marks the request context so the follow-up
// recordAndCharge cannot settle over the partial.
func (s *Server) commitIncompleteAttempt(ctx context.Context, backend, model string, promptTokens, completionTokens int, reason string) {
    if s.attemptJournal == nil {
        return
    }
    key := s.journalKeyFor(ctx, backend)
    if key == "" {
        return
    }
    partial := attemptjournal.Usage{
        PromptTokens:     int64(promptTokens),
        CompletionTokens: int64(completionTokens),
    }
    if err := s.attemptJournal.CommitIncomplete(key, partial, backend, model, reason); err != nil {
        slog.Warn("attempt journal: incomplete commit failed", "error", err, "backend", backend, "model", model)
        return
    }
    slog.Warn("attempt journal: incomplete attempt recorded with zero billable usage",
        "backend", backend, "model", model, "reason", reason,
        "prompt_tokens", promptTokens, "completion_tokens", completionTokens)
}

// attemptJournalIncomplete reports whether the request's attempt already has
// a zero-billable incomplete record that must not be settled over.
func attemptJournalIncomplete(ctx context.Context) bool {
    marked, _ := ctx.Value(attemptJournalIncompleteKey{}).(bool)
    return marked
}

// recoverAttemptJournal replays pending (settled-but-unpublished) records
// into the cost ledger after a restart, then marks them published. Called
// once from New after the cost tracker exists. Failures are logged, never
// fatal: the journal keeps the pending record for the next restart.
func (s *Server) recoverAttemptJournal() error {
    if s.attemptJournal == nil {
        return nil
    }
    return s.attemptJournal.Recover(func(rec attemptjournal.Record) error {
        if s.costTracker == nil {
            return nil
        }
        prompt := int(rec.Usage.PromptTokens)
        completion := int(rec.Usage.CompletionTokens)
        s.costTracker.Record(attemptJournalRecoveredKeyName, rec.Backend, rec.Model, prompt, completion)
        slog.Info("attempt journal: recovered pending usage after restart",
            "client_request_id", rec.ClientRequestID, "backend", rec.Backend,
            "model", rec.Model, "prompt_tokens", prompt, "completion_tokens", completion)
        return nil
    })
}
