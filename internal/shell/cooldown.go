package shell

import (
    "context"
    "errors"
    "fmt"
    "log/slog"
    "net"
    "net/http"
    "strings"
    "sync"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
)

// UpstreamCooldown (#896) is the deterministic single-node outlier-ejection
// state for the shell proxy plane: N consecutive same-class failures of one
// upstream URL eject it for cooldown_seconds and the proxy short-circuits to
// a structured 503 without dialing. Design contract:
// docs/shell-upstream-cooldown.md.
type UpstreamCooldown struct {
    mu           sync.Mutex
    enabled      bool
    threshold    int
    window       time.Duration
    streakClass  map[string]string
    streakCount  map[string]int
    ejectedUntil map[string]time.Time
}

// Failure classes (#896 design table). A streak counts consecutive failures
// of the same class for the same upstream; a different class starts a new
// streak so a mixed failure pattern (one timeout between refused dials)
// cannot eject a merely flaky upstream.
const (
    ClassConnectFail = "connect_fail"
    ClassTimeout     = "timeout"
    ClassServerError = "server_error"
)

func NewUpstreamCooldown(cfg config.ShellUpstreamCooldownConfig) *UpstreamCooldown {
    cd := &UpstreamCooldown{
        enabled:      cfg.Enabled,
        threshold:    cfg.FailureThreshold,
        window:       time.Duration(cfg.CooldownSeconds) * time.Second,
        streakClass:  make(map[string]string),
        streakCount:  make(map[string]int),
        ejectedUntil: make(map[string]time.Time),
    }
    if cd.threshold <= 0 {
        cd.threshold = 3
    }
    if cd.window <= 0 {
        cd.window = 60 * time.Second
    }
    return cd
}

// expireAllForTest ages out every ejection window without sleeping (test
// seam; production recovery is wall-clock only, per the design contract).
func (cd *UpstreamCooldown) expireAllForTest() {
    cd.mu.Lock()
    cd.ejectedUntil = make(map[string]time.Time)
    cd.mu.Unlock()
}

// Check reports whether the upstream is currently ejected and, if so, the
// remaining back-off window. Disabled cooldowns never eject.
func (cd *UpstreamCooldown) Check(upstream string) (bool, time.Duration) {
    if !cd.enabled {
        return false, 0
    }
    cd.mu.Lock()
    defer cd.mu.Unlock()
    until, ok := cd.ejectedUntil[upstream]
    if !ok {
        return false, 0
    }
    remaining := time.Until(until)
    if remaining <= 0 {
        // Window over: the next request dials normally. Streak counters were
        // cleared at ejection, so a post-expiry failure builds a fresh streak.
        delete(cd.ejectedUntil, upstream)
        return false, 0
    }
    return true, remaining
}

// RecordFailure folds one failure into the upstream's per-class streak and
// ejects when the threshold is reached. Disabled cooldowns ignore it.
func (cd *UpstreamCooldown) RecordFailure(upstream, class string) {
    if !cd.enabled {
        return
    }
    cd.mu.Lock()
    defer cd.mu.Unlock()
    if cd.streakClass[upstream] != class {
        cd.streakClass[upstream] = class
        cd.streakCount[upstream] = 0
    }
    cd.streakCount[upstream]++
    if cd.streakCount[upstream] < cd.threshold {
        return
    }
    cd.ejectedUntil[upstream] = time.Now().Add(cd.window)
    delete(cd.streakCount, upstream)
    delete(cd.streakClass, upstream)
    slog.Warn("shell proxy upstream ejected into cooldown",
        "upstream", upstream, "failure_class", class,
        "threshold", cd.threshold, "cooldown_seconds", int(cd.window.Seconds()))
}

// RecordSuccess resets the upstream's streak — the process answered with a
// status below 500, so it is alive and answering. This is also the recovery
// signal after an ejection window expires.
func (cd *UpstreamCooldown) RecordSuccess(upstream string) {
    if !cd.enabled {
        return
    }
    cd.mu.Lock()
    defer cd.mu.Unlock()
    if _, wasEjected := cd.ejectedUntil[upstream]; wasEjected {
        delete(cd.ejectedUntil, upstream)
        slog.Info("shell proxy upstream recovered after cooldown", "upstream", upstream)
    }
    delete(cd.streakCount, upstream)
    delete(cd.streakClass, upstream)
}

// classifyTransportError maps a ReverseProxy ErrorHandler error to a failure
// class: timeouts (deadline, context or net timeout) vs everything else
// (refused, reset, EOF — the process is not answering).
func classifyTransportError(err error) string {
    if err == nil {
        return ClassConnectFail
    }
    if errors.Is(err, context.DeadlineExceeded) ||
        strings.Contains(err.Error(), "context deadline exceeded") {
        return ClassTimeout
    }
    var netErr net.Error
    if errors.As(err, &netErr) && netErr.Timeout() {
        return ClassTimeout
    }
    return ClassConnectFail
}

// SetUpstreamCooldown wires the cooldown into the proxy (server setup; same
// injection pattern as SetRevokedChecker). nil = disabled.
func (p *Proxy) SetUpstreamCooldown(cd *UpstreamCooldown) {
    p.cooldown = cd
}

// cooldownEnvelope serves the structured 503 for an ejected upstream. The
// message carries the remaining window so clients back off deterministically
// (PRD §7.2 envelope shape, retryable=true).
func cooldownEnvelope(w http.ResponseWriter, moduleID string, remaining time.Duration) {
    WriteEnvelope(w, http.StatusServiceUnavailable, "backend_cooldown",
        fmt.Sprintf("module %q upstream is in failure cooldown; retry in %ds",
            moduleID, int(remaining.Seconds())+1), moduleID, true)
}
