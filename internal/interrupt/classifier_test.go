package interrupt

import (
    "testing"
)

func Test951_L0DropsNonFinalLowConfidence(t *testing.T) {
    c := New(Config{})
    d := c.Classify(Input{
        Utterance: Utterance{ID: "u1", Text: "嗯那个", IsFinal: false, Confidence: 0.30},
    })
    if d.Level != LevelDrop {
        t.Fatalf("level = %s, want drop", d.Level)
    }
    if d.Stage != StageL0 {
        t.Fatalf("stage = %s, want L0", d.Stage)
    }
}

func Test951_L0DropsTTSSelfEcho(t *testing.T) {
    c := New(Config{})
    d := c.Classify(Input{
        Utterance: Utterance{ID: "u2", Text: "好的我已经完成任务了", IsFinal: true, Confidence: 0.95},
        SpokenWindow: "现在我来执行删除操作，好的我已经完成任务了，还有什么需要",
    })
    if d.Level != LevelDrop {
        t.Fatalf("level = %s, want drop (TTS self-echo)", d.Level)
    }
    if d.Reason != "tts_echo" {
        t.Fatalf("reason = %s, want tts_echo", d.Reason)
    }
}

func Test951_L0PassesFinalHighConfidence(t *testing.T) {
    c := New(Config{})
    d := c.Classify(Input{
        Utterance: Utterance{ID: "u3", Text: "停下", IsFinal: true, Confidence: 0.95},
    })
    if d.Level != LevelHardAbort {
        t.Fatalf("level = %s (%s), want hard_abort through L0+L1", d.Level, d.Reason)
    }
}
