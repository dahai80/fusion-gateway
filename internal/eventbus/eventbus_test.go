package eventbus

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

func fixedNow() time.Time { return time.Unix(1700000000, 0) }

func newTestSession(t *testing.T, buf *bytes.Buffer) *Session {
	t.Helper()
	NowFn = fixedNow
	t.Cleanup(func() { NowFn = time.Now })
	return NewSession("01940000-7dec-7c00-8000-000000000001", NewRecorder(buf), testLogger(t))
}

func testLogger(t *testing.T) *slog.Logger {
	t.Helper()
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestEnvelopeWireFields(t *testing.T) {
	e := Envelope{
		SessionID: "s", EpochID: 3, RevID: 2, SeqID: 7, TsMs: 42,
		Type: "appended", Payload: json.RawMessage(`{"rev":2}`),
	}
	b, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	want := `"session_id":"s","epoch_id":3,"rev_id":2,"seq_id":7,"ts_ms":42,"type":"appended","payload":{"rev":2}`
	if !strings.Contains(string(b), want) {
		t.Fatalf("wire fields drifted:\n got %s\nwant substring %s", b, want)
	}
}

func TestFenceStaleEpochDropped(t *testing.T) {
	var buf bytes.Buffer
	s := newTestSession(t, &buf)
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	if err := s.Execute(); err != nil {
		t.Fatal(err)
	}
	ok, reason := s.Interrupt(Signal{Level: SteerLevel, OriginEpoch: 0})
	if !ok {
		t.Fatalf("first steer should be accepted, got %q", reason)
	}
	// Late signal still carries the pre-steer epoch: must be fenced.
	ok, reason = s.Interrupt(Signal{Level: AppendLevel, OriginEpoch: 0, Payload: json.RawMessage(`{"kind":"GuiActionCmd"}`)})
	if ok || reason != DroppedStaleEpoch {
		t.Fatalf("stale signal accepted: ok=%v reason=%q", ok, reason)
	}
	if got := s.DroppedCount(); got != 1 {
		t.Fatalf("dropped count = %d, want 1", got)
	}
	_, epoch, rev := s.Snapshot()
	if epoch != 1 || rev != 0 {
		t.Fatalf("fencing state mutated by stale signal: epoch=%d rev=%d", epoch, rev)
	}
	if !strings.Contains(buf.String(), `"type":"action_dropped"`) {
		t.Fatalf("ActionDropped audit event missing in stream: %s", buf.String())
	}
}

func TestFourInterruptLevels(t *testing.T) {
	var buf bytes.Buffer
	s := newTestSession(t, &buf)
	// APPEND in IDLE: inapplicable.
	if ok, reason := s.Interrupt(Signal{Level: AppendLevel, OriginEpoch: 0}); ok || reason != DroppedInapplicable {
		t.Fatalf("append in IDLE accepted: ok=%v reason=%q", ok, reason)
	}
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	// HARD_ABORT in PREFILLING: accepted, epoch advances.
	if ok, _ := s.Interrupt(Signal{Level: HardAbortLevel, OriginEpoch: 0}); !ok {
		t.Fatal("hard abort in PREFILLING should be accepted")
	}
	state, epoch, _ := s.Snapshot()
	if state != StateSuspended || epoch != 1 {
		t.Fatalf("after hard abort state=%s epoch=%d", state, epoch)
	}
	if err := s.Resume(); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	if err := s.Execute(); err != nil {
		t.Fatal(err)
	}
	// APPEND in EXECUTING: rev advances, payload queued.
	if ok, _ := s.Interrupt(Signal{Level: AppendLevel, OriginEpoch: 1, Payload: json.RawMessage(`"more"`)}); !ok {
		t.Fatal("append in EXECUTING should be accepted")
	}
	_, _, rev := s.Snapshot()
	if rev != 1 {
		t.Fatalf("rev = %d, want 1", rev)
	}
	if appends := s.PendingAppends(); len(appends) != 1 || string(appends[0]) != `"more"` {
		t.Fatalf("pending appends = %s", appends)
	}
	if appends := s.PendingAppends(); len(appends) != 0 {
		t.Fatalf("pending appends not drained: %s", appends)
	}
	// STEER in EXECUTING.
	if ok, _ := s.Interrupt(Signal{Level: SteerLevel, OriginEpoch: 1}); !ok {
		t.Fatal("steer in EXECUTING should be accepted")
	}
	state, epoch, _ = s.Snapshot()
	if state != StateSteering || epoch != 2 {
		t.Fatalf("after steer state=%s epoch=%d", state, epoch)
	}
	// IGNORE level is never accepted and mutates nothing.
	if ok, _ := s.Interrupt(Signal{Level: IgnoreLevel, OriginEpoch: 2}); ok {
		t.Fatal("IGNORE must not report accepted")
	}
	_, epoch, _ = s.Snapshot()
	if epoch != 2 {
		t.Fatalf("IGNORE moved epoch to %d", epoch)
	}
}

func TestHardAbortBudgetConstant(t *testing.T) {
	if HardAbortBudget != 15*time.Millisecond {
		t.Fatalf("HardAbortBudget = %s, want 15ms (osagent-dual-1226 contract)", HardAbortBudget)
	}
}

func TestReplayConcurrentAppendOutOfOrderSteer(t *testing.T) {
	var buf bytes.Buffer
	s := newTestSession(t, &buf)
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	if err := s.Execute(); err != nil {
		t.Fatal(err)
	}
	// Concurrent APPENDs: both accepted, stream order is mutex order.
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.Interrupt(Signal{Level: AppendLevel, OriginEpoch: 0, Payload: json.RawMessage(`"tail"`)})
		}()
	}
	wg.Wait()
	// Out-of-order STEER: epoch jumps to 1, a second steer still carrying
	// origin 0 must be fenced.
	s.Interrupt(Signal{Level: SteerLevel, OriginEpoch: 0})
	s.Interrupt(Signal{Level: SteerLevel, OriginEpoch: 0})
	// Late GuiActionCmd after the steer: fenced exactly once.
	s.Interrupt(Signal{Level: AppendLevel, OriginEpoch: 0, Payload: json.RawMessage(`{"kind":"GuiActionCmd"}`)})

	liveDropped := s.DroppedCount()
	if liveDropped != 2 {
		t.Fatalf("live dropped = %d, want 2 (out-of-order steer + late GuiActionCmd)", liveDropped)
	}
	if err := s.recorder.Close(); err != nil {
		t.Fatal(err)
	}

	envs, err := LoadStream(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	rebuilt, err := ReplayStream(envs, testLogger(t))
	if err != nil {
		t.Fatal(err)
	}
	lState, lEpoch, lRev := s.Snapshot()
	rState, rEpoch, rRev := rebuilt.Snapshot()
	if lState != rState || lEpoch != rEpoch || lRev != rRev {
		t.Fatalf("replay drift: live(state=%s epoch=%d rev=%d) rebuilt(state=%s epoch=%d rev=%d)",
			lState, lEpoch, lRev, rState, rEpoch, rRev)
	}
	if rebuilt.DroppedCount() != liveDropped {
		t.Fatalf("replay dropped = %d, want %d", rebuilt.DroppedCount(), liveDropped)
	}
	dropped := 0
	for _, e := range envs {
		if e.Type == EventActionDropped {
			dropped++
		}
	}
	if dropped != 2 {
		t.Fatalf("ActionDropped fired %d times in stream, want exactly 2", dropped)
	}
	if rebuilt.seq != s.seq {
		t.Fatalf("replay seq = %d, want %d", rebuilt.seq, s.seq)
	}
}
