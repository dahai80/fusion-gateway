package server

import (
    "errors"
    "fmt"
    "log/slog"
    "os"
    "path/filepath"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/safego"
)

// ErrInstanceLockHeld is returned when another gateway process already owns
// the data dir.
var ErrInstanceLockHeld = fmt.Errorf("another gateway instance is using the data dir")

// staleLockPid reads the pid a previous run left in the lock file; 0 when
// absent or unparseable.
func staleLockPid(f *os.File) int {
	b := make([]byte, 32)
	n, err := f.ReadAt(b, 0)
	if err != nil && n == 0 {
		return 0
	}
	var pid int
	if _, err := fmt.Sscanf(string(b[:n]), "%d", &pid); err != nil {
		return 0
	}
	return pid
}

// AcquireInstanceLock takes an exclusive, non-blocking flock on
// <data_dir>/gateway.lock and returns its release function.
//
// #401 follow-up: fusion-supervisor relaunches the gateway the instant a
// manual `start.sh stop` reaps it, so a restart can briefly run two processes
// against one data dir. Both then write store.data_dir/shell_manifests.json
// through the same .tmp path, and the loser's rename failed with
// "no such file or directory" (the in-process saveMu cannot serialize across
// processes). One of them also loses the port bind. The lock makes that
// deterministic: the second process fails before touching any state.
func AcquireInstanceLock(dataDir string) (func(), error) {
	dir := config.ExpandPath(dataDir)
	if dir == "" {
		// Every other DataDir consumer treats empty as "persistence off"
		// (server.go:557, shell.go:56, shell.go:172): no state is written, so
		// there is nothing for a second process to corrupt. Failing here would
		// refuse to boot a stateless gateway — visible warning instead.
		slog.Warn("instance lock skipped: store.data_dir is unset (no persistent state to guard; set it to serialize multiple processes)")
		return func() {}, nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("instance lock: create %s: %w", dir, err)
	}
	path := filepath.Join(dir, "gateway.lock")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("instance lock: open %s: %w", path, err)
	}
	if err := flockExclusiveNB(f); err != nil {
		holder := staleLockPid(f)
		f.Close()
		if holder > 0 {
			return nil, fmt.Errorf("%w (lock %s, holder pid %d): %v", ErrInstanceLockHeld, path, holder, err)
		}
		return nil, fmt.Errorf("%w (lock %s): %v", ErrInstanceLockHeld, path, err)
	}
	// #757: a lock still carrying a dead pid means the previous run ended
	// without graceful shutdown (SIGKILL-class: jetsam / memory pressure /
	// external kill — Go fatal output would have landed in the launch log).
	// Named loudly so post-mortems connect an abrupt-death gap in the log to
	// a concrete termination class instead of "process just dies".
	if prevPid := staleLockPid(f); prevPid > 0 && prevPid != os.Getpid() && !processAlive(prevPid) {
		slog.Warn("previous gateway run exited without shutdown (stale instance lock pid)",
			"previous_pid", prevPid,
			"hint", "check launch logs for the death window; SIGKILL-class termination leaves no in-process trace",
		)
	}
	if err := f.Truncate(0); err == nil {
		_, _ = f.WriteString(fmt.Sprintf("%d\n", os.Getpid()))
	}
	slog.Info("instance lock acquired", "path", path, "pid", os.Getpid())
	return func() {
		if err := flockRelease(f); err != nil {
			slog.Warn("instance lock release failed", "path", path, "error", err)
		}
		_ = f.Close()
	}, nil
}

// ErrHandoverTakeoverDeadline is returned by handoverTakeoverLoop when the
// grace window for the old process to release the instance lock expires.
var ErrHandoverTakeoverDeadline = fmt.Errorf("handover takeover deadline exceeded")

// handoverTakeoverDeadline bounds how long a handover boot (#776) serves
// concurrently with the old process while waiting for the instance lock.
// Orchestrated blue-green restarts release the lock within the graceful
// drain window (graceful_shutdown_timeout + 15s, start.sh), so 15 minutes
// is far above every legitimate handover; a boot still waiting after that
// is a split-brain (the old process was started outside start.sh, or is
// wedged) and must die instead of silently double-serving the port.
var handoverTakeoverDeadline = 15 * time.Minute

// handoverTakeoverLoop polls AcquireInstanceLock until the lock is taken
// over (nil) or the deadline passes (ErrHandoverTakeoverDeadline). The
// caller decides the failure action — the production wrapper exits the
// process fail-closed, tests assert on the error.
func handoverTakeoverLoop(dataDir string) error {
	deadline := time.Now().Add(handoverTakeoverDeadline)
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for range ticker.C {
		rel, err := AcquireInstanceLock(dataDir)
		if err == nil {
			slog.Info("handover boot: instance lock taken over after old process exit", "pid", os.Getpid())
			_ = rel // keep until process exit; explicit release would race the poll
			return nil
		}
		if !errors.Is(err, ErrInstanceLockHeld) {
			return fmt.Errorf("handover lock takeover poll stopped on unexpected error: %w", err)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%w (no lock takeover within %s; the old process never exited)", ErrHandoverTakeoverDeadline, handoverTakeoverDeadline)
		}
	}
	return nil
}

// AcquireInstanceLockForHandover is the blue-green restart variant of
// AcquireInstanceLock (#776): the handover instance boots while the old
// process is still serving, so the exclusive flock is expected to be held.
// It takes the lock immediately when free (fresh handover after a crash);
// when held it does NOT fail-fast — a background poll takes over the lock as
// soon as the old process releases it, preserving the "at most one lock
// holder" invariant without blocking the boot or the port bind. The returned
// release is a no-op in the deferred case (kernel releases flock at process
// exit; the takeover goroutine's file handle dies with the process).
func AcquireInstanceLockForHandover(dataDir string) (func(), error) {
	release, err := AcquireInstanceLock(dataDir)
	if err == nil {
		return release, nil
	}
	if !errors.Is(err, ErrInstanceLockHeld) {
		return nil, err
	}
	slog.Info("handover boot: instance lock held by old process, takeover poll armed", "pid", os.Getpid())
    // CI bare-goroutine gate: background work goes through safego. GoRestart
    // fits the poll loop — a panic restarts the poller, a normal return (lock
    // taken over) leaves it dead.
    safego.GoRestart("handover-instance-lock-takeover", func() {
        if err := handoverTakeoverLoop(dataDir); err != nil {
            // Fail closed (#1006): a handover boot whose old process never
            // exits is a permanent double-bind of the SO_REUSEPORT listener.
            // Dying frees the port copy; the surviving instance keeps the
            // lock and the traffic.
            slog.Error("handover boot failed to take over the instance lock; exiting fail-closed",
                "pid", os.Getpid(), "error", err)
            os.Exit(config.ExitCodeAlreadyRunning)
        }
    })
    return func() {}, nil
}
