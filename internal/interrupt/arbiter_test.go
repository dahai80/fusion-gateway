package interrupt

import (
    "testing"
    "time"
)

func Test951_SeverityLatchSealsHardAbort(t *testing.T) {
    a := NewArbiter(time.Now)
    in := Input{Utterance: Utterance{ID: "u1", Text: "停下", IsFinal: true, Confidence: 0.95}, State: "EXECUTING"}
    d := a.Apply(in, Decision{Level: LevelHardAbort, Stage: StageL1, Reason: "hard_stop_phrase"})
    if d.Level != LevelHardAbort {
        t.Fatalf("first hard_abort must pass, got %s/%s", d.Level, d.Reason)
    }
    d2 := a.Apply(in, Decision{Level: LevelSteer, Stage: StageL2, Reason: "l2_steer"})
    if d2.Level != LevelDrop || d2.Reason != "sealed_hard_abort" {
        t.Fatalf("post-abort lower signal must drop: %s/%s", d2.Level, d2.Reason)
    }
    d3 := a.Apply(in, Decision{Level: LevelHardAbort, Stage: StageL1, Reason: "hard_stop_phrase"})
    if d3.Level != LevelHardAbort {
        t.Fatalf("hard_abort repeat on sealed id must still abort: %s", d3.Level)
    }
}

func Test951_PartialSteerDowngrade(t *testing.T) {
    a := NewArbiter(time.Now)
    in := Input{
        Utterance:    Utterance{ID: "u2", Text: "换个方案吧", IsFinal: true, Confidence: 0.9},
        State:        "EXECUTING",
        SteeredHalf:  true,
        SpawnedEpoch: 7,
        ActiveEpoch:  7,
    }
    d := a.Apply(in, Decision{Level: LevelSteer, Stage: StageL2, Reason: "l2_steer"})
    if d.Level != LevelAppend || d.Reason != "steer_downgrade_append" {
        t.Fatalf("partial-steer must downgrade to append: %s/%s", d.Level, d.Reason)
    }
    // Different epoch: real STEER passes through.
    in2 := in
    in2.ActiveEpoch = 9
    d2 := a.Apply(in2, Decision{Level: LevelSteer, Stage: StageL2, Reason: "l2_steer"})
    if d2.Level != LevelSteer {
        t.Fatalf("steer across epochs must pass: %s", d2.Level)
    }
}

func Test951_AppendUpsertIdempotent(t *testing.T) {
    a := NewArbiter(time.Now)
    in := Input{Utterance: Utterance{ID: "u3", Text: "补充一下背景", IsFinal: true, Confidence: 0.9}, State: "EXECUTING"}
    d := a.Apply(in, Decision{Level: LevelAppend, Stage: StageL2, Reason: "l2_append"})
    if d.Level != LevelAppend {
        t.Fatalf("append must pass: %s/%s", d.Level, d.Reason)
    }
    // Same utterance id again: upsert (idempotent, no second append event).
    d2 := a.Apply(in, Decision{Level: LevelAppend, Stage: StageL2, Reason: "l2_append"})
    if d2.Level != LevelAppend || d2.Reason != "append_upsert" {
        t.Fatalf("re-append same id must upsert: %s/%s", d2.Level, d2.Reason)
    }
}

func Test951_FingerprintWindowDedup(t *testing.T) {
    base := time.Now()
    clk := struct{ t time.Time }{base}
    a := NewArbiter(func() time.Time { return clk.t })
    in := Input{Utterance: Utterance{ID: "v1", Text: "先等等", IsFinal: true, Confidence: 0.9}, State: "EXECUTING"}
    d1 := a.Apply(in, Decision{Level: LevelSteer, Stage: StageL1, Reason: "confirm_dismiss_steer"})
    if d1.Level != LevelSteer {
        t.Fatalf("first must pass: %s/%s", d1.Level, d1.Reason)
    }
    // Same text, different utterance id, within 600ms -> duplicate.
    in2 := in
    in2.Utterance.ID = "v2"
    d2 := a.Apply(in2, Decision{Level: LevelSteer, Stage: StageL1, Reason: "confirm_dismiss_steer"})
    if d2.Level != LevelDrop || d2.Reason != "duplicate_fingerprint" {
        t.Fatalf("duplicate within 600ms must drop: %s/%s", d2.Level, d2.Reason)
    }
    // After 600ms window: passes again.
    clk.t = base.Add(700 * time.Millisecond)
    d3 := a.Apply(in2, Decision{Level: LevelSteer, Stage: StageL1, Reason: "confirm_dismiss_steer"})
    if d3.Level != LevelSteer {
        t.Fatalf("past window must pass: %s/%s", d3.Level, d3.Reason)
    }
}
