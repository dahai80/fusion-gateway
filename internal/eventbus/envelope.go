// Package eventbus implements the full-duplex control-plane event bus
// contract from architecture/osagent-dual-1226.md (issue #946): fenced
// envelopes, a per-session state machine, four interrupt levels, and an
// append-only JSONL record/replay pair for deterministic tests.
package eventbus

import (
	"encoding/json"
	"time"
)

// BlobRef addresses an out-of-band large payload. Phase 1 transports carry
// payloads inline; BlobRef exists so producers can switch without a wire
// change.
type BlobRef struct {
	Path     string `json:"path"`
	ObjectID string `json:"object_id,omitempty"`
	SHA256   string `json:"sha256"`
}

// Envelope is the wire form of every bus event. Ordering rules:
// epoch_id increments on STEER/HARD_ABORT, rev_id increments on APPEND,
// seq_id is monotonic per session.
type Envelope struct {
	SessionID string          `json:"session_id"`
	EpochID   uint64          `json:"epoch_id"`
	RevID     uint64          `json:"rev_id"`
	SeqID     uint64          `json:"seq_id"`
	TsMs      int64           `json:"ts_ms"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload,omitempty"`
}

// Event types emitted by the session state machine.
const (
	EventStateChanged     = "state_changed"
	EventAppended         = "appended"
	EventSteered          = "steered"
	EventHardAborted      = "hard_aborted"
	EventInterruptIgnored = "interrupt_ignored"
	EventActionDropped    = "action_dropped"
)

// State is the gateway-side session state machine. The executor keeps its
// own final fence (fusion-executor#91/#94); this side only fences route
// admission.
type State string

const (
	StateIdle            State = "IDLE"
	StatePrefilling      State = "PREFILLING"
	StateExecuting       State = "EXECUTING"
	StateAwaitingConfirm State = "AWAITING_CONFIRM"
	StateSteering        State = "STEERING"
	StateSuspended       State = "SUSPENDED"
)

// active reports whether the session is mid-turn and can be interrupted.
func (s State) active() bool {
	switch s {
	case StatePrefilling, StateExecuting, StateAwaitingConfirm, StateSteering:
		return true
	}
	return false
}

// InterruptLevel is one of the four duplex interrupt levels.
type InterruptLevel string

const (
	IgnoreLevel    InterruptLevel = "IGNORE"
	AppendLevel    InterruptLevel = "APPEND"
	SteerLevel     InterruptLevel = "STEER"
	HardAbortLevel InterruptLevel = "HARD_ABORT"
)

// HardAbortBudget is the end-to-end ceiling for HARD_ABORT application
// (osagent-dual-1226.md: 15 ms, executor HID latch driven). Apply paths
// log a warning when exceeded; the budget itself is a contract constant.
const HardAbortBudget = 15 * time.Millisecond

// Signal is an inbound interrupt request. OriginEpoch carries the caller's
// view of the session epoch for the route-admission fence.
type Signal struct {
	Level       InterruptLevel  `json:"level"`
	OriginEpoch uint64          `json:"origin_epoch"`
	Payload     json.RawMessage `json:"payload,omitempty"`
}

// DroppedReason values explain Interrupt rejections and audit events.
const (
	DroppedStaleEpoch   = "stale_epoch"
	DroppedInapplicable = "inapplicable_state"
)

// NowFn is overridable for deterministic tests.
var NowFn = time.Now
