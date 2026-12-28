package hardware

import (
    "log/slog"
    "sync"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/logthrottle"
)

// mlxMetricsWarn (#984): the engine-metrics scraper polls every ~2s; when
// the credential contract is wrong (e.g. the inference key lacks the
// management scope fusion-mlx requires on /metrics) every cycle would log
// an identical WARN forever. Throttle to one line per interval and carry
// the suppressed count so the signal is never silently lost.
type mlxMetricsWarn struct {
    mu        sync.Mutex
    throttle  *logthrottle.Throttle
}

func newMLXMetricsWarn(interval time.Duration) *mlxMetricsWarn {
    return &mlxMetricsWarn{throttle: logthrottle.New(interval)}
}

func (w *mlxMetricsWarn) warn(err error) {
    w.mu.Lock()
    defer w.mu.Unlock()
    if ok, suppressed := w.throttle.AllowWithSuppressed("mlx_metrics"); ok {
        slog.Warn("mlx metrics collection error",
            "error", err, "suppressed", suppressed,
            "hint", "hardware.mlx_metrics.api_key must carry the fusion-mlx management scope for /metrics")
    }
}

var defaultMLXMetricsWarn = newMLXMetricsWarn(60 * time.Second)

// warnMLXMetricsError is the production warn path (throttled).
func warnMLXMetricsError(err error) {
    defaultMLXMetricsWarn.warn(err)
}

// warnMLXMetricsErrorWith is the test seam.
func warnMLXMetricsErrorWith(w *mlxMetricsWarn, err error) {
    w.warn(err)
}
