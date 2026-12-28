package interrupt

import (
    "strings"
    "unicode"
)

// InterruptLevel (#951): the four verdict levels from the #946 event bus
// contract, plus two classifier-internal outcomes (drop at L0, escalate to
// the L2 semantic router).
type Level string

const (
    LevelDrop     Level = "drop"
    LevelIgnore   Level = "IGNORE"
    LevelAppend   Level = "APPEND"
    LevelSteer    Level = "STEER"
    LevelHardAbort Level = "HARD_ABORT"
    LevelEscalate Level = "escalate_l2"
)

// Stage (#951): which classifier layer produced the verdict. L0 echo gate,
// L1 deterministic rules, L2 semantic router, L3 arbiter (dedup post-pass).
type Stage string

const (
    StageL0 Stage = "L0"
    StageL1 Stage = "L1"
    StageL2 Stage = "L2"
    StageL3 Stage = "L3"
)

// Utterance (#951): one ASR fragment from the osagent voice pipeline.
type Utterance struct {
    ID         string  // utterance_id (stable across interim fragments)
    Text       string
    IsFinal    bool
    Confidence float64
    // Speculative-trigger fields for interim fragments: GapMS is the audio
    // gap since the previous fragment; NewChars the appended character count.
    GapMS   int
    NewChars int
}

// Input (#951): everything the classifier may consult. SpokenWindow is the
// recent TTS output (~1500ms window) used for echo suppression; State is
// the session's GatewayState (e.g. EXECUTING, AWAITING_CONFIRM).
type Input struct {
    Utterance    Utterance
    SpokenWindow string
    State        string
    // Partial-STEER context (L3 rule 2): SteeredHalf marks that an earlier
    // fragment of this utterance already STEERed to SpawnedEpoch; a final
    // STEER against ActiveEpoch == SpawnedEpoch downgrades to APPEND.
    SteeredHalf  bool
    SpawnedEpoch uint64
    ActiveEpoch  uint64
}

// Decision (#951): classifier verdict. Stage records which layer decided;
// Reason is a stable machine-readable token for logs/events.
type Decision struct {
    Level  Level
    Stage  Stage
    Reason string
}

// Config (#951): thresholds (zero = defaults). SemanticRouter is the L2
// hook; nil means ambiguous utterances fall back to IGNORE.
type Config struct {
    MinInterimConfidence float64
    EchoWindowRunes      int
    SemanticRouter       func(text string) Decision
}

// Classifier (#951): stateless per-call L0/L1 logic with an optional L2
// router. L3 dedup (severity latch, fingerprint window) lives in Arbiter.
type Classifier struct {
    cfg Config
}

// New builds a classifier with defaults applied.
func New(cfg Config) *Classifier {
    if cfg.MinInterimConfidence <= 0 {
        cfg.MinInterimConfidence = 0.45
    }
    if cfg.EchoWindowRunes <= 0 {
        cfg.EchoWindowRunes = 1500 / 4 // ~1500ms of spoken CJK at 250ms/char
    }
    return &Classifier{cfg: cfg}
}

// Classify runs L0 (echo gate) then L1 (deterministic rules), escalating
// unresolved utterances to L2 when a router is wired. Pure function — no
// shared state; cross-utterance dedup is the Arbiter's job.
func (c *Classifier) Classify(in Input) Decision {
    // L0: non-final fragments below the confidence floor are ASR noise.
    if !in.Utterance.IsFinal && in.Utterance.Confidence < c.cfg.MinInterimConfidence {
        return Decision{Level: LevelDrop, Stage: StageL0, Reason: "interim_low_confidence"}
    }
    // L0: TTS self-echo — the fragment matches a substring of what we just
    // spoke (speaker hearing their own assistant). Trim spoken window head
    // to bound the containment scan.
    if in.Utterance.Text != "" && in.SpokenWindow != "" {
        if echoMatch(in.SpokenWindow, in.Utterance.Text, c.cfg.EchoWindowRunes) {
            return Decision{Level: LevelDrop, Stage: StageL0, Reason: "tts_echo"}
        }
    }
    if d, ok := classifyL1(in); ok {
        return d
    }
    if c.cfg.SemanticRouter != nil {
        if d := c.cfg.SemanticRouter(in.Utterance.Text); d.Level != "" {
            d.Stage = StageL2
            return d
        }
    }
    return Decision{Level: LevelIgnore, Stage: StageL1, Reason: "no_rule_match"}
}

// echoMatch reports whether text appears in the tail of spoken (the most
// recent windowRunes runes), tolerating whitespace differences.
func echoMatch(spoken, text string, windowRunes int) bool {
    rSpoken := []rune(spoken)
    if len(rSpoken) > windowRunes {
        rSpoken = rSpoken[len(rSpoken)-windowRunes:]
    }
    window := normalizeEcho(string(rSpoken))
    probe := normalizeEcho(text)
    return probe != "" && strings.Contains(window, probe)
}

// normalizeEcho lowercases latin letters and strips whitespace/punctuation
// so ASR spacing noise cannot break the containment check.
func normalizeEcho(s string) string {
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
