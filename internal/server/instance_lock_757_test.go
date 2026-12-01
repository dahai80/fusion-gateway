package server

import (
    "fmt"
    "os"
    "path/filepath"
    "testing"
)

// #757: a lock file left by a dead previous run must still be acquirable
// (the stale-pid warning is advisory), and the fresh pid must overwrite it.
func Test757_InstanceLockStaleDeadPid(t *testing.T) {
    dir := t.TempDir()
    path := filepath.Join(dir, "gateway.lock")
    deadPid := 999999999 // above every platform's pid_max — provably not alive
    if err := os.WriteFile(path, []byte(fmt.Sprintf("%d\n", deadPid)), 0o600); err != nil {
        t.Fatalf("seed lock: %v", err)
    }
    release, err := AcquireInstanceLock(dir)
    if err != nil {
        t.Fatalf("acquire over stale dead-pid lock failed: %v", err)
    }
    defer release()
    b, _ := os.ReadFile(path)
    if got := fmt.Sprintf("%d", os.Getpid()); string(b[:len(b)-1]) != got {
        t.Fatalf("lock pid = %q, want %q", string(b), got+"\n")
    }
}

func Test757_StaleLockPidParse(t *testing.T) {
    f, err := os.CreateTemp(t.TempDir(), "lock")
    if err != nil {
        t.Fatalf("temp: %v", err)
    }
    defer f.Close()
    if _, err := f.WriteString("12345\n"); err != nil {
        t.Fatalf("write: %v", err)
    }
    if got := staleLockPid(f); got != 12345 {
        t.Fatalf("staleLockPid = %d, want 12345", got)
    }
    if err := f.Truncate(0); err != nil {
        t.Fatalf("truncate: %v", err)
    }
    if got := staleLockPid(f); got != 0 {
        t.Fatalf("empty lock pid = %d, want 0", got)
    }
}

func Test757_ProcessAliveSelf(t *testing.T) {
    if !processAlive(os.Getpid()) {
        t.Fatalf("self must be alive")
    }
    if processAlive(999999999) {
        t.Fatalf("out-of-range pid must not report alive")
    }
}
