package interrupt

import (
    "testing"
)

func Test951_NegationGuardrailBlocksAbort(t *testing.T) {
    c := New(Config{})
    cases := []struct {
        text string
        state string
    }{
        {"don't stop yet", "EXECUTING"},
        {"别停，继续", "EXECUTING"},
        {"stop button is red", "EXECUTING"},
        {"按下停止按钮", "EXECUTING"},
    }
    for _, tc := range cases {
        d := c.Classify(Input{Utterance: Utterance{ID: "n1", Text: tc.text, IsFinal: true, Confidence: 0.95}, State: tc.state})
        if d.Level != LevelIgnore || d.Reason != "negation_guardrail" {
            t.Fatalf("%q: level=%s reason=%s, want ignore/negation_guardrail", tc.text, d.Level, d.Reason)
        }
    }
}

func Test951_AwaitingConfirmStateMapping(t *testing.T) {
    c := New(Config{})
    d := c.Classify(Input{Utterance: Utterance{ID: "c1", Text: "确认", IsFinal: true, Confidence: 0.9}, State: StateAwaitingConfirm})
    if d.Level != LevelAppend || d.Reason != "confirm_approve" {
        t.Fatalf("confirm: %s/%s, want append/confirm_approve", d.Level, d.Reason)
    }
    d = c.Classify(Input{Utterance: Utterance{ID: "c2", Text: "算了", IsFinal: true, Confidence: 0.9}, State: StateAwaitingConfirm})
    if d.Level != LevelSteer || d.Reason != "confirm_dismiss_steer" {
        t.Fatalf("dismiss: %s/%s, want steer/confirm_dismiss_steer", d.Level, d.Reason)
    }
}

func Test951_AgreementPrunedOutsideConfirm(t *testing.T) {
    c := New(Config{})
    d := c.Classify(Input{Utterance: Utterance{ID: "a1", Text: "好的", IsFinal: true, Confidence: 0.9}, State: "EXECUTING"})
    if d.Level != LevelIgnore || d.Reason != "agreement_pruned" {
        t.Fatalf("%s/%s, want ignore/agreement_pruned", d.Level, d.Reason)
    }
}

func Test951_SpeculativeInterimHardStop(t *testing.T) {
    c := New(Config{})
    d := c.Classify(Input{Utterance: Utterance{
        ID: "s1", Text: "立即停止", IsFinal: false, Confidence: 0.9,
        GapMS: 200, NewChars: 4,
    }, State: "EXECUTING"})
    if d.Level != LevelHardAbort || d.Reason != "hard_stop_speculative" {
        t.Fatalf("%s/%s, want hard_abort/hard_stop_speculative", d.Level, d.Reason)
    }
    // Below throttle: no trigger.
    d = c.Classify(Input{Utterance: Utterance{
        ID: "s2", Text: "立即停止", IsFinal: false, Confidence: 0.9,
        GapMS: 100, NewChars: 4,
    }, State: "EXECUTING"})
    if d.Level == LevelHardAbort {
        t.Fatalf("gap below 150ms must not speculatively fire")
    }
}

func Test951_LongAmbiguousEscalatesToL2(t *testing.T) {
    escalated := false
    c := New(Config{SemanticRouter: func(text string) Decision {
        escalated = true
        return Decision{Level: LevelSteer, Reason: "l2_steer"}
    }})
    d := c.Classify(Input{Utterance: Utterance{
        ID: "l1", Text: "把刚才生成的那个报告重新排版一下再发给我", IsFinal: true, Confidence: 0.9,
    }, State: "EXECUTING"})
    if !escalated || d.Stage != StageL2 || d.Level != LevelSteer {
        t.Fatalf("long utterance must escalate: escalated=%v stage=%s level=%s", escalated, d.Stage, d.Level)
    }
}

func Test951_NoRouterAmbiguousFallsToIgnore(t *testing.T) {
    c := New(Config{})
    d := c.Classify(Input{Utterance: Utterance{
        ID: "l2", Text: "把刚才生成的那个报告重新排版一下再发给我", IsFinal: true, Confidence: 0.9,
    }, State: "EXECUTING"})
    if d.Level != LevelIgnore {
        t.Fatalf("level=%s, want ignore without L2 router", d.Level)
    }
}
