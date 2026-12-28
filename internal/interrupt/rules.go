package interrupt

import (
    "strings"
    "unicode"
)

// Hard-stop phrases (#951 L1): isolated utterances of <= 6 CJK chars or
// <= 3 English words that map to HARD_ABORT. Matched on the normalized
// full utterance only (not substrings of longer sentences).
var hardStopCJK = []string{
    "停下", "停住", "停止", "住手", "别动了", "立即停止", "停止任务", "停止执行",
}

var hardStopEN = []string{
    "stop", "stop it", "abort", "cancel that", "stop now", "hard stop",
}

// Negation/UI guardrails (#951): phrases containing these tokens must NOT
// abort even when a hard-stop word appears — the speaker is describing or
// negating, not commanding.
var negationGuards = []string{
    "don't stop", "do not stop", "dont stop", "别停", "不要停", "别停下",
    "stop button", "停止按钮", "暂停键", "pause key", "stop sign", "停止标志",
}

// Agreement words (#951): in AWAITING_CONFIRM they approve; elsewhere they
// are chatter and prune to IGNORE.
var agreementWords = []string{
    "ok", "okay", "confirm", "yes", "确认", "好的", "行", "可以", "嗯", "好",
}

// Dismiss words (#951): in AWAITING_CONFIRM they steer (abandon the
// confirmation); elsewhere they stay ambiguous and escalate.
var dismissWords = []string{
    "forget it", "never mind", "cancel", "算了", "不用了", "取消", "算了算了",
}

// State names mirrored from the #946 event bus GatewayState values.
const (
    StateAwaitingConfirm = "AWAITING_CONFIRM"
)

// classifyL1 runs the deterministic rule lane. ok=false means no rule
// matched (caller escalates to L2 or prunes to IGNORE).
func classifyL1(in Input) (Decision, bool) {
    text := normalize(in.Utterance.Text)
    if text == "" {
        return Decision{}, false
    }
    words := strings.Fields(text)
    runes := []rune(text)
    cjk := countCJK(runes)

    // Negation/UI guardrails win over everything else: descriptive speech
    // containing a guard token never aborts.
    for _, g := range negationGuards {
        if strings.Contains(text, normalize(g)) {
            return Decision{Level: LevelIgnore, Stage: StageL1, Reason: "negation_guardrail"}, true
        }
    }

    // Isolated hard stop: the whole utterance is a hard-stop phrase.
    // Final fragments only — interim fragments fire through the speculative
    // throttle below so a flaky ASR interim cannot abort a live task.
    if in.Utterance.IsFinal && ((cjk > 0 && cjk <= 6 && len(runes) <= 6) || len(words) <= 3) {
        for _, p := range hardStopCJK {
            if text == normalize(p) {
                return hardAbortDecision(in), true
            }
        }
        for _, p := range hardStopEN {
            if text == normalize(p) {
                return hardAbortDecision(in), true
            }
        }
    }

    // Context-sensitive mapping by session state.
    switch in.State {
    case StateAwaitingConfirm:
        for _, w := range agreementWords {
            if text == normalize(w) {
                return Decision{Level: LevelAppend, Stage: StageL1, Reason: "confirm_approve"}, true
            }
        }
        for _, w := range dismissWords {
            if text == normalize(w) {
                return Decision{Level: LevelSteer, Stage: StageL1, Reason: "confirm_dismiss_steer"}, true
            }
        }
    default:
        for _, w := range agreementWords {
            if text == normalize(w) {
                return Decision{Level: LevelIgnore, Stage: StageL1, Reason: "agreement_pruned"}, true
            }
        }
    }

    // Speculative interim trigger (#951): interim fragments may fire L1 on
    // a throttle (>= 150ms gap AND >= 4 new chars) — a long hard-stop
    // tail arriving mid-stream should not wait for ASR finality.
    if !in.Utterance.IsFinal && in.Utterance.GapMS >= 150 && in.Utterance.NewChars >= 4 {
        for _, p := range hardStopCJK {
            if strings.HasSuffix(text, normalize(p)) && cjk <= 6 {
                return hardAbortDecision(in), true
            }
        }
    }

    // Ambiguous long utterances escalate to L2.
    if cjk > 6 || len(words) > 3 {
        return Decision{Level: LevelEscalate, Stage: StageL1, Reason: "ambiguous_long"}, false
    }
    return Decision{}, false
}

// hardAbortDecision is the HARD_ABORT verdict; final fragments abort
// directly, speculative interims mark the reason so callers can correlate.
func hardAbortDecision(in Input) Decision {
    if in.Utterance.IsFinal {
        return Decision{Level: LevelHardAbort, Stage: StageL1, Reason: "hard_stop_phrase"}
    }
    return Decision{Level: LevelHardAbort, Stage: StageL1, Reason: "hard_stop_speculative"}
}

// normalize lowercases and strips punctuation/whitespace for phrase
// comparison.
func normalize(s string) string {
    var b strings.Builder
    for _, r := range s {
        switch {
        case unicode.IsSpace(r) || unicode.IsPunct(r):
        case unicode.IsUpper(r):
            b.WriteRune(unicode.ToLower(r))
        default:
            b.WriteRune(r)
        }
    }
    return b.String()
}

func countCJK(runes []rune) int {
    n := 0
    for _, r := range runes {
        if unicode.Is(unicode.Han, r) {
            n++
        }
    }
    return n
}
