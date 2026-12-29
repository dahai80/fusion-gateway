package hardware

import (
    "bytes"
    "log/slog"
    "strings"
    "sync"
    "testing"
    "time"
)

func Test984_MLXMetricsWarnThrottled(t *testing.T) {
    var mu sync.Mutex
    var buf bytes.Buffer
    prev := slog.Default()
    slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
    t.Cleanup(func() { slog.SetDefault(prev) })

    throttler := newMLXMetricsWarn(50 * time.Millisecond)
    warnMLXMetricsErrorWith(throttler, errTest984("mlx metrics returned status 401"))
    warnMLXMetricsErrorWith(throttler, errTest984("mlx metrics returned status 401"))
    warnMLXMetricsErrorWith(throttler, errTest984("mlx metrics returned status 401"))

    time.Sleep(60 * time.Millisecond)
    warnMLXMetricsErrorWith(throttler, errTest984("mlx metrics returned status 401"))

    mu.Lock()
    out := buf.String()
    mu.Unlock()
    got := strings.Count(out, "mlx metrics collection error")
    if got != 2 {
        t.Fatalf("expected 2 warn lines for 4 failures across the interval, got %d: %s", got, out)
    }
    if !strings.Contains(out, "suppressed=2") {
        t.Fatalf("expected second emit to carry suppressed=2, got: %s", out)
    }
}

type errTest984 string

func (e errTest984) Error() string { return string(e) }
