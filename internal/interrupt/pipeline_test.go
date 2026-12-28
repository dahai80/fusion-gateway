package interrupt

import (
    "testing"

    "github.com/fusion-gateway/fusion-gateway/internal/eventbus"
)

func Test951_PipelineFeedsSessionInterrupt(t *testing.T) {
    reg := NewRegistry()
    sess := eventbus.NewSession("s1", nil, nil)
    if err := sess.Start(); err != nil {
        t.Fatalf("start: %v", err)
    }
    if err := sess.Execute(); err != nil {
        t.Fatalf("execute: %v", err)
    }
    reg.Put("s1", sess)

    c := New(Config{})
    in := Input{Utterance: Utterance{ID: "u1", Text: "停下", IsFinal: true, Confidence: 0.95}, State: "EXECUTING", ActiveEpoch: 0}
    d := c.Classify(in)
    d = reg.Arbiter().Apply(in, d)
    res := reg.ApplyDecision("s1", in, d)
    if !res.Applied {
        t.Fatalf("hard_abort should apply: %v/%v", res.Applied, res.FenceReason)
    }
    _, epoch, _ := sess.Snapshot()
    if epoch != 1 {
        t.Fatalf("epoch = %d, want 1 after hard abort", epoch)
    }
}

func Test951_PipelineDropDoesNotTouchSession(t *testing.T) {
    reg := NewRegistry()
    sess := eventbus.NewSession("s2", nil, nil)
    if err := sess.Start(); err != nil {
        t.Fatalf("start: %v", err)
    }
    if err := sess.Execute(); err != nil {
        t.Fatalf("execute: %v", err)
    }
    reg.Put("s2", sess)

    in := Input{Utterance: Utterance{ID: "u2", Text: "嗯那个", IsFinal: false, Confidence: 0.30}, State: "EXECUTING", ActiveEpoch: 0}
    c := New(Config{})
    d := c.Classify(in)
    d = reg.Arbiter().Apply(in, d)
    res := reg.ApplyDecision("s2", in, d)
    if res.Applied {
        t.Fatalf("drop decision must not reach the session")
    }
    _, epoch, _ := sess.Snapshot()
    if epoch != 0 {
        t.Fatalf("epoch = %d, want 0", epoch)
    }
}

func Test951_PipelineStaleEpochFenced(t *testing.T) {
    reg := NewRegistry()
    sess := eventbus.NewSession("s3", nil, nil)
    if err := sess.Start(); err != nil {
        t.Fatalf("start: %v", err)
    }
    if err := sess.Execute(); err != nil {
        t.Fatalf("execute: %v", err)
    }
    // Steer once so active epoch = 1.
    if _, reason := sess.Interrupt(eventbus.Signal{Level: eventbus.SteerLevel, OriginEpoch: 0}); reason != "" {
        t.Fatalf("seed steer rejected: %s", reason)
    }
    reg.Put("s3", sess)

    in := Input{Utterance: Utterance{ID: "u3", Text: "停下", IsFinal: true, Confidence: 0.95}, State: "EXECUTING", ActiveEpoch: 0}
    c := New(Config{})
    d := c.Classify(in)
    d = reg.Arbiter().Apply(in, d)
    res := reg.ApplyDecision("s3", in, d)
    if res.Applied {
        t.Fatalf("late origin_epoch must be fenced out")
    }
    if res.FenceReason != "stale_epoch" {
        t.Fatalf("fence reason = %s, want stale_epoch", res.FenceReason)
    }
}
