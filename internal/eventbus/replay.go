package eventbus

import (
	"encoding/json"
	"fmt"
	"log/slog"
)

// ReplayStream rebuilds a session's fenced state from a recorded envelope
// stream, applying events in file order. It returns the rebuilt session so
// tests can assert final epoch/rev/state/dropped counters. Streams recorded
// by Session produce identical rebuilt state because the mutex order that
// produced the stream is the stream order.
func ReplayStream(envs []Envelope, log *slog.Logger) (*Session, error) {
	if len(envs) == 0 {
		return nil, fmt.Errorf("eventbus: replay of empty stream")
	}
	s := NewSession(envs[0].SessionID, nil, log)
	for _, e := range envs {
		if e.SessionID != s.id {
			return nil, fmt.Errorf("eventbus: replay stream mixes sessions %s and %s", s.id, e.SessionID)
		}
		s.seq = e.SeqID
		switch e.Type {
		case EventStateChanged:
			var p struct {
				From string `json:"from"`
				To   string `json:"to"`
			}
			if err := json.Unmarshal(e.Payload, &p); err != nil {
				return nil, fmt.Errorf("eventbus: replay state_changed: %w", err)
			}
			s.state = State(p.To)
		case EventAppended:
			s.rev = e.RevID
			s.appends = append(s.appends, e.Payload)
		case EventSteered:
			s.epoch = e.EpochID
			s.state = StateSteering
		case EventHardAborted:
			s.epoch = e.EpochID
			s.state = StateSuspended
		case EventActionDropped:
			s.dropped++
		case EventInterruptIgnored:
			// No fencing state change.
		default:
			return nil, fmt.Errorf("eventbus: replay unknown event type %q", e.Type)
		}
	}
	return s, nil
}
