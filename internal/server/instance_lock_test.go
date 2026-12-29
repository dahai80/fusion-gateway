package server

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAcquireInstanceLock_SecondAcquireFails(t *testing.T) {
	dir := t.TempDir()

	release, err := AcquireInstanceLock(dir)
	if err != nil {
		t.Fatalf("first acquire: %v", err)
	}
	defer release()

	if _, err := AcquireInstanceLock(dir); !errors.Is(err, ErrInstanceLockHeld) {
		t.Fatalf("second acquire err = %v, want ErrInstanceLockHeld", err)
	}
}

func TestAcquireInstanceLock_ReleaseAllowsReacquire(t *testing.T) {
	dir := t.TempDir()

	release, err := AcquireInstanceLock(dir)
	if err != nil {
		t.Fatalf("first acquire: %v", err)
	}
	release()

	release2, err := AcquireInstanceLock(dir)
	if err != nil {
		t.Fatalf("reacquire after release: %v", err)
	}
	release2()
}

func TestAcquireInstanceLock_CreatesDataDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "nested", "data")

	release, err := AcquireInstanceLock(dir)
	if err != nil {
		t.Fatalf("acquire on missing dir: %v", err)
	}
	release()
}

func TestAcquireInstanceLock_EmptyDataDirIsNoop(t *testing.T) {
	release, err := AcquireInstanceLock("")
	if err != nil {
		t.Fatalf("empty data dir: want no-op, got error %v", err)
	}
	if release == nil {
		t.Fatal("empty data dir: want a callable no-op release, got nil")
	}
	release()
}

func TestAcquireInstanceLock_ErrorNamesHolderPid(t *testing.T) {
    dir := t.TempDir()

    release, err := AcquireInstanceLock(dir)
    if err != nil {
        t.Fatalf("first acquire: %v", err)
    }
    defer release()

    _, err = AcquireInstanceLock(dir)
    if !errors.Is(err, ErrInstanceLockHeld) {
        t.Fatalf("second acquire err = %v, want ErrInstanceLockHeld", err)
    }
    if !strings.Contains(err.Error(), fmt.Sprintf("holder pid %d", os.Getpid())) {
        t.Fatalf("held error must name the live holder pid, got: %v", err)
    }
}

func TestHandoverTakeoverLoop_DeadlineFailsClosed(t *testing.T) {
    dir := t.TempDir()

    release, err := AcquireInstanceLock(dir)
    if err != nil {
        t.Fatalf("holder acquire: %v", err)
    }
    defer release()

    prev := handoverTakeoverDeadline
    handoverTakeoverDeadline = 80 * time.Millisecond
    t.Cleanup(func() { handoverTakeoverDeadline = prev })

    err = handoverTakeoverLoop(dir)
    if err == nil {
        t.Fatal("takeover loop against a lock held past the deadline must return an error (fail closed)")
    }
    if !errors.Is(err, ErrHandoverTakeoverDeadline) {
        t.Fatalf("err = %v, want ErrHandoverTakeoverDeadline", err)
    }
}

func TestHandoverTakeoverLoop_TakesOverAfterRelease(t *testing.T) {
    dir := t.TempDir()

    release, err := AcquireInstanceLock(dir)
    if err != nil {
        t.Fatalf("holder acquire: %v", err)
    }

    prev := handoverTakeoverDeadline
    handoverTakeoverDeadline = 5 * time.Second
    t.Cleanup(func() { handoverTakeoverDeadline = prev })

    done := make(chan error, 1)
    go func() { done <- handoverTakeoverLoop(dir) }()
    time.Sleep(120 * time.Millisecond)
    release()
    select {
    case err := <-done:
        if err != nil {
            t.Fatalf("takeover after release: %v", err)
        }
    case <-time.After(3 * time.Second):
        t.Fatal("takeover loop never returned after holder release")
    }
}
