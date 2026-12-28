package server

import (
    "encoding/json"
    "io"
    "log/slog"
    "net/http"

    "github.com/fusion-gateway/fusion-gateway/internal/interrupt"
)

// interruptClassifyRequest (#951): one ASR fragment plus the session
// context the classifier and the #946 epoch fence need. ActiveEpoch is the
// caller's view of the session epoch — a late caller is fenced out by
// Session.Interrupt (stale_epoch) rather than aborting a newer task.
type interruptClassifyRequest struct {
    SessionID    string `json:"session_id"`
    State        string `json:"state"`
    ActiveEpoch  uint64 `json:"active_epoch"`
    SpawnedEpoch uint64 `json:"spawned_epoch"`
    SteeredHalf  bool   `json:"steered_half"`
    SpokenWindow string `json:"spoken_window"`
    Utterance    struct {
        ID         string  `json:"id"`
        Text       string  `json:"text"`
        IsFinal    bool    `json:"is_final"`
        Confidence float64 `json:"confidence"`
        GapMS      int     `json:"gap_ms"`
        NewChars   int     `json:"new_chars"`
    } `json:"utterance"`
}

// SetInterruptRegistry wires the classifier registry + classifier
// (main.go builds both only when interrupt.enabled=true; nil = 404).
func (s *Server) SetInterruptRegistry(reg *interrupt.Registry, cls *interrupt.Classifier) {
    s.interruptRegistry = reg
    s.interruptClassifier = cls
}

// handleInterruptClassify (POST /gateway/v1/interrupt/classify): classify
// one utterance through L0/L1/L3 and apply the verdict at the session's
// epoch fence. Response carries the decision, the apply result, and the
// session's current fencing state so the caller can resync.
func (s *Server) handleInterruptClassify(w http.ResponseWriter, r *http.Request) {
    reg := s.interruptRegistry
    if reg == nil {
        http.Error(w, `{"error":{"message":"interrupt classifier disabled"}}`, http.StatusNotFound)
        return
    }
    if r.Method != http.MethodPost {
        http.Error(w, `{"error":{"message":"Method not allowed"}}`, http.StatusMethodNotAllowed)
        return
    }
    body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
    if err != nil {
        http.Error(w, `{"error":{"message":"read body failed"}}`, http.StatusBadRequest)
        return
    }
    var req interruptClassifyRequest
    if err := json.Unmarshal(body, &req); err != nil || req.SessionID == "" {
        http.Error(w, `{"error":{"message":"invalid request body"}}`, http.StatusBadRequest)
        return
    }

    in := interrupt.Input{
        Utterance: interrupt.Utterance{
            ID:         req.Utterance.ID,
            Text:       req.Utterance.Text,
            IsFinal:    req.Utterance.IsFinal,
            Confidence: req.Utterance.Confidence,
            GapMS:      req.Utterance.GapMS,
            NewChars:   req.Utterance.NewChars,
        },
        SpokenWindow: req.SpokenWindow,
        State:        req.State,
        ActiveEpoch:  req.ActiveEpoch,
        SpawnedEpoch: req.SpawnedEpoch,
        SteeredHalf:  req.SteeredHalf,
    }
    d := s.interruptClassifier.Classify(in)
    d = reg.Arbiter().Apply(in, d)
    res := reg.ApplyDecision(req.SessionID, in, d)

    state, epoch, rev := "", uint64(0), uint64(0)
    if sess := reg.Get(req.SessionID); sess != nil {
        st, e, rv := sess.Snapshot()
        state = string(st)
        epoch, rev = e, rv
    }
    slog.Info("interrupt classify",
        "session", req.SessionID, "level", d.Level, "stage", d.Stage,
        "reason", d.Reason, "applied", res.Applied, "fence", res.FenceReason)
    writeJSON(w, http.StatusOK, map[string]any{
        "decision": map[string]any{
            "level":  string(d.Level),
            "stage":  string(d.Stage),
            "reason": d.Reason,
        },
        "applied":      res.Applied,
        "fence_reason": res.FenceReason,
        "session": map[string]any{
            "state": state,
            "epoch": epoch,
            "rev":   rev,
        },
    })
}
