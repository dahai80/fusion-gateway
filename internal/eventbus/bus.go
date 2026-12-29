package eventbus

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"
	"time"
)

// Session is the per-session fenced state machine. All methods are safe
// for concurrent use; the mutex serializes fencing decisions so the event
// order is the mutex order (deterministic under replay).
type Session struct {
	mu       sync.Mutex
	id       string
	state    State
	epoch    uint64
	rev      uint64
	seq      uint64
	dropped  uint64
	appends  []json.RawMessage
	recorder *Recorder
	log      *slog.Logger
}

// NewSession creates a session in IDLE state at epoch/rev 0. recorder may
// be nil (no JSONL sink).
func NewSession(id string, recorder *Recorder, log *slog.Logger) *Session {
	if log == nil {
		log = slog.Default()
	}
	return &Session{
		id:       id,
		state:    StateIdle,
		recorder: recorder,
		log:      log,
	}
}

// Snapshot returns the current fencing state.
func (s *Session) Snapshot() (state State, epoch uint64, rev uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state, s.epoch, s.rev
}

// PendingAppends drains and returns queued APPEND payloads for the executor.
func (s *Session) PendingAppends() []json.RawMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.appends
	s.appends = nil
	return out
}

// DroppedCount returns how many signals were fenced out (ActionDropped).
func (s *Session) DroppedCount() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dropped
}

// Start moves IDLE to PREFILLING.
func (s *Session) Start() error { return s.transition(StatePrefilling) }

// Execute moves PREFILLING to EXECUTING.
func (s *Session) Execute() error { return s.transition(StateExecuting) }

// AwaitConfirm moves EXECUTING to AWAITING_CONFIRM.
func (s *Session) AwaitConfirm() error { return s.transition(StateAwaitingConfirm) }

// Suspend moves any active state to SUSPENDED without touching the epoch
// (epoch only moves on STEER/HARD_ABORT per the contract).
func (s *Session) Suspend() error { return s.transition(StateSuspended) }

func (s *Session) transition(next State) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := validTransition(s.state, next); err != nil {
		s.emitLocked(EventInterruptIgnored, map[string]string{
			"reason": DroppedInapplicable, "from": string(s.state), "to": string(next),
		})
		return err
	}
	prev := s.state
	s.state = next
	s.emitLocked(EventStateChanged, map[string]string{
		"from": string(prev), "to": string(next),
	})
	return nil
}

func validTransition(from, to State) error {
	switch {
	case from == StateIdle && to == StatePrefilling:
	case from == StatePrefilling && to == StateExecuting:
	case from == StateExecuting && to == StateAwaitingConfirm:
	case from.active() && to == StateSuspended:
	case from == StateSteering && to == StateExecuting:
	case from == StateAwaitingConfirm && to == StateIdle:
	case from == StateSuspended && to == StateIdle:
	default:
		return fmt.Errorf("eventbus: illegal transition %s -> %s", from, to)
	}
	return nil
}

// Resume returns SUSPENDED to IDLE for a fresh turn.
func (s *Session) Resume() error { return s.transition(StateIdle) }

// Interrupt applies an inbound signal under the route-admission fence.
// Returns accepted=true on effect; accepted=false with a DroppedReason on
// fence rejection. Stale origin epochs (origin < active) are dropped
// without mutating fencing state.
func (s *Session) Interrupt(sig Signal) (bool, string) {
	start := NowFn()
	s.mu.Lock()
	defer s.mu.Unlock()

	if sig.OriginEpoch < s.epoch {
		s.dropped++
		s.log.Warn("interrupt signal fenced out by route admission",
			"session", s.id, "level", sig.Level,
			"origin_epoch", sig.OriginEpoch, "active_epoch", s.epoch)
		s.emitLocked(EventActionDropped, map[string]any{
			"reason": DroppedStaleEpoch, "level": sig.Level,
			"origin_epoch": sig.OriginEpoch, "active_epoch": s.epoch,
		})
		return false, DroppedStaleEpoch
	}

	switch sig.Level {
	case AppendLevel:
		if s.state != StateExecuting && s.state != StateSteering {
			return s.rejectLocked(sig, DroppedInapplicable)
		}
		s.rev++
		s.appends = append(s.appends, sig.Payload)
		s.emitLocked(EventAppended, map[string]any{"rev": s.rev})
		return true, ""
	case SteerLevel:
		if s.state != StateExecuting && s.state != StateSteering {
			return s.rejectLocked(sig, DroppedInapplicable)
		}
		s.epoch++
		s.state = StateSteering
		s.emitLocked(EventSteered, map[string]any{"epoch": s.epoch})
		return true, ""
	case HardAbortLevel:
		if !s.state.active() {
			return s.rejectLocked(sig, DroppedInapplicable)
		}
		s.epoch++
		s.state = StateSuspended
		s.emitLocked(EventHardAborted, map[string]any{"epoch": s.epoch})
		if elapsed := time.Since(start); elapsed > HardAbortBudget {
			s.log.Warn("hard abort apply exceeded budget",
				"session", s.id, "elapsed", elapsed, "budget", HardAbortBudget)
		}
		return true, ""
	case IgnoreLevel:
		s.emitLocked(EventInterruptIgnored, map[string]any{"level": sig.Level})
		return false, DroppedInapplicable
	default:
		return s.rejectLocked(sig, DroppedInapplicable)
	}
}

func (s *Session) rejectLocked(sig Signal, reason string) (bool, string) {
	s.log.Warn("interrupt signal inapplicable for session state",
		"session", s.id, "level", sig.Level, "state", s.state)
	s.emitLocked(EventInterruptIgnored, map[string]any{
		"reason": reason, "level": sig.Level, "state": s.state,
	})
	return false, DroppedInapplicable
}

// emitLocked stamps and records an event. Caller must hold s.mu.
func (s *Session) emitLocked(typ string, payload any) {
	if s.recorder == nil {
		return
	}
	s.seq++
	p, err := json.Marshal(payload)
	if err != nil {
		s.log.Error("eventbus payload marshal failed", "session", s.id, "type", typ, "error", err)
		p = []byte(`{"marshal_error":true}`)
	}
	s.recorder.Record(Envelope{
		SessionID: s.id,
		EpochID:   s.epoch,
		RevID:     s.rev,
		SeqID:     s.seq,
		TsMs:      NowFn().UnixMilli(),
		Type:      typ,
		Payload:   p,
	})
}
