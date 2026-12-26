package media

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// dylibPath locates the fusion-shm dynamic library built from the sibling
// fusion-shm repository. Tests skip when it has not been built.
func dylibPath(t *testing.T) string {
	t.Helper()
	if env := os.Getenv("FUSION_SHM_DYLIB"); env != "" {
		return env
	}
	_, thisFile, _, _ := runtime.Caller(0)
	candidate := filepath.Join(filepath.Dir(thisFile), "..", "..", "..", "fusion-shm", "target", "release", "libfusion_shm.dylib")
	if _, err := os.Stat(candidate); err != nil {
		t.Skipf("fusion-shm dylib not built at %s (run: cargo build --release in fusion-shm)", candidate)
	}
	return candidate
}

func TestManagerLifecycle(t *testing.T) {
	mgr, err := NewManager(ManagerOptions{Slots: 4, Stride: 16384})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	if err := mgr.Start(dylibPath(t)); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer mgr.Close()

	if got := mgr.Epoch(); got != 1 {
		t.Fatalf("epoch after start = %d, want 1", got)
	}
	ring := mgr.ring
	slot, generation, err := ring.Publish([]byte("frame-0"), 1, 0, 1<<40)
	if err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if err := ring.Acquire(slot, generation, 3); err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	buf := make([]byte, 64)
	n, err := ring.Read(slot, generation, buf)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if string(buf[:n]) != "frame-0" {
		t.Fatalf("Read = %q, want frame-0", buf[:n])
	}
	if !ring.Release(slot, generation, 3) {
		t.Fatal("Release = false, want true")
	}
	// Epoch authority: advancing the epoch expires outstanding leases.
	if err := mgr.AdvanceEpoch(2); err != nil {
		t.Fatalf("AdvanceEpoch: %v", err)
	}
	if _, _, err := ring.Publish([]byte("late"), 1, 0, 1<<40); err == nil {
		t.Fatal("Publish with stale epoch succeeded, want error")
	}
	// Scavenger: reclaiming an unknown worker is a no-op, not an error.
	if err := mgr.HandleWorkerEOF(9); err != nil {
		t.Fatalf("HandleWorkerEOF: %v", err)
	}
}

func TestManagerOptionsValidation(t *testing.T) {
	if _, err := NewManager(ManagerOptions{Slots: 0, Stride: 16384}); err == nil {
		t.Fatal("zero slots accepted")
	}
	if _, err := NewManager(ManagerOptions{Slots: 4, Stride: 1000}); err == nil {
		t.Fatal("non-page-multiple stride accepted")
	}
	if _, err := NewManager(ManagerOptions{Slots: 4, Stride: 32 << 20}); err == nil {
		t.Fatal("oversized stride accepted")
	}
}

func TestManagerNotStarted(t *testing.T) {
	mgr, err := NewManager(ManagerOptions{Slots: 4, Stride: 16384})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	if err := mgr.AdvanceEpoch(2); err != ErrNotStarted {
		t.Fatalf("AdvanceEpoch before Start = %v, want ErrNotStarted", err)
	}
	if err := mgr.HandleWorkerEOF(1); err != ErrNotStarted {
		t.Fatalf("HandleWorkerEOF before Start = %v, want ErrNotStarted", err)
	}
}
