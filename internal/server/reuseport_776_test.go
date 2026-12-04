package server

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// #776: SO_REUSEPORT must allow two listeners on the same addr — the
// blue-green handover binds while the old process still serves.
func TestListenReusePort_TwoListenersSameAddr(t *testing.T) {
	addr := "127.0.0.1:0"
	ln1, err := listenReusePort(addr)
	if err != nil {
		t.Fatalf("first bind: %v", err)
	}
	defer ln1.Close()
	ln2, err := listenReusePort(ln1.Addr().String())
	if err != nil {
		t.Fatalf("second bind on same addr: %v", err)
	}
	defer ln2.Close()
}

// #776: handover lock boots while the old process holds the lock; the
// takeover poll must acquire it after the old process releases — proven by
// a subsequent strict acquire failing with ErrInstanceLockHeld.
func TestAcquireInstanceLockForHandover_TakesOverAfterRelease(t *testing.T) {
	dir := t.TempDir()
	oldRelease, err := AcquireInstanceLock(dir)
	if err != nil {
		t.Fatalf("old process lock: %v", err)
	}
	handoverRelease, err := AcquireInstanceLockForHandover(dir)
	if err != nil {
		t.Fatalf("handover boot must not fail while old lock held: %v", err)
	}
	defer handoverRelease()
	oldRelease()
	// Takeover proof = the lock file pid rewritten to our pid by the poll
	// goroutine (a strict probe here would race the takeover tick for the
	// freed lock and both outcomes are legitimate).
	pidPath := filepath.Join(dir, "gateway.lock")
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		b, err := os.ReadFile(pidPath)
		if err == nil && string(b) == itoa(os.Getpid()) {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("takeover poll did not acquire the lock within 5s")
}

// #776: handover lock takes the lock immediately when it is free (fresh
// handover after a crash leaves no holder).
func TestAcquireInstanceLockForHandover_FreeLockAcquired(t *testing.T) {
	dir := t.TempDir()
	release, err := AcquireInstanceLockForHandover(dir)
	if err != nil {
		t.Fatalf("free-lock handover must succeed: %v", err)
	}
	defer release()
	_, err = AcquireInstanceLock(dir)
	if !errors.Is(err, ErrInstanceLockHeld) {
		t.Fatalf("strict acquire after handover = %v, want ErrInstanceLockHeld", err)
	}
}

// #776: lock file records the handover pid once taken over (stale-lock
// forensics keep working across blue-green restarts).
func TestAcquireInstanceLockForHandover_LockFilePidWritten(t *testing.T) {
	dir := t.TempDir()
	oldRelease, err := AcquireInstanceLock(dir)
	if err != nil {
		t.Fatalf("old lock: %v", err)
	}
	_, err = AcquireInstanceLockForHandover(dir)
	if err != nil {
		t.Fatalf("handover: %v", err)
	}
	oldRelease()
	deadline := time.Now().Add(5 * time.Second)
	pidPath := filepath.Join(dir, "gateway.lock")
	for time.Now().Before(deadline) {
		b, err := os.ReadFile(pidPath)
		if err == nil && string(b) == itoa(os.Getpid()) {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("lock file pid not rewritten by takeover")
}

func itoa(pid int) string {
	return fmt.Sprintf("%d\n", pid)
}
