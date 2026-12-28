package interrupt

import (
    "sync"
    "time"
)

// FingerprintWindowMS (#951 L3 rule 4): identical normalized text within
// this window is a VAD pause re-segmentation duplicate.
const FingerprintWindowMS = 600

// fpSeen records which utterance id set a fingerprint and when, so the
// same id repeating its text (interim upserts, latch checks) is not treated
// as a re-segmentation duplicate — only a DIFFERENT id within the window is.
type fpSeen struct {
    id string
    at time.Time
}

// Arbiter (#951 L3): cross-utterance dedup over classifier verdicts.
// Four rules from the issue: (1) monotonic severity latch — once an
// utterance id produced HARD_ABORT it is sealed, lower levels never
// back-propagate; (2) partial-STEER final-state downgrade — a final STEER
// against the already-steered epoch becomes a blackboard APPEND; (3)
// blackboard idempotent upsert — re-APPEND with the same utterance id
// overwrites instead of duplicating; (4) 600ms fingerprint sliding window
// absorbing re-segmentation duplicates.
type Arbiter struct {
    mu   sync.Mutex
    now  func() time.Time
    latch map[string]Level   // utterance id -> sealed level
    print map[string]fpSeen  // normalized text fingerprint -> last seen
    appended map[string]bool // utterance id -> has open APPEND
}

// NewArbiter builds the arbiter; now is injectable for tests.
func NewArbiter(now func() time.Time) *Arbiter {
    if now == nil {
        now = time.Now
    }
    return &Arbiter{
        now:      now,
        latch:    make(map[string]Level),
        print:    make(map[string]fpSeen),
        appended: make(map[string]bool),
    }
}

// Apply filters a classifier decision through the dedup rules. Level/Reason
// may be rewritten (downgrade or drop); a dropped decision is never
// forwarded to the session.
func (a *Arbiter) Apply(in Input, d Decision) Decision {
    a.mu.Lock()
    defer a.mu.Unlock()
    now := a.now()

    // Rule 4: fingerprint window (skip drop-level — noise never dedups).
    if d.Level != LevelDrop && in.Utterance.Text != "" {
        fp := normalize(in.Utterance.Text)
        if last, ok := a.print[fp]; ok && last.id != in.Utterance.ID &&
            now.Sub(last.at) < FingerprintWindowMS*time.Millisecond {
            return Decision{Level: LevelDrop, Stage: StageL3, Reason: "duplicate_fingerprint"}
        }
        a.print[fp] = fpSeen{id: in.Utterance.ID, at: now}
    }

    // Rule 1: monotonic severity latch.
    if sealed, ok := a.latch[in.Utterance.ID]; ok {
        if d.Level != LevelHardAbort || sealed == LevelHardAbort {
            if d.Level != LevelHardAbort {
                return Decision{Level: LevelDrop, Stage: StageL3, Reason: "sealed_hard_abort"}
            }
        }
    }

    // Rule 2: partial-STEER final-state downgrade.
    if d.Level == LevelSteer && in.SteeredHalf && in.SpawnedEpoch > 0 && in.ActiveEpoch == in.SpawnedEpoch {
        d = Decision{Level: LevelAppend, Stage: StageL3, Reason: "steer_downgrade_append"}
    }

    // Rule 3: blackboard idempotent upsert.
    if d.Level == LevelAppend {
        if a.appended[in.Utterance.ID] {
            return Decision{Level: LevelAppend, Stage: StageL3, Reason: "append_upsert"}
        }
        a.appended[in.Utterance.ID] = true
    }

    if d.Level == LevelHardAbort {
        a.latch[in.Utterance.ID] = LevelHardAbort
    }
    return d
}
