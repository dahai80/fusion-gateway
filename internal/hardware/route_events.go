package hardware

import (
    "bufio"
    "context"
    "encoding/json"
    "errors"
    "io"
    "log/slog"
    "net"
    "time"
)

const routeEventMaxLineBytes = 64 * 1024

type routeEventListener struct {
    path          string
    refresh       func(event string)
    retryInterval time.Duration
}

func newRouteEventListener(path string, refresh func(string)) *routeEventListener {
    return &routeEventListener{path: path, refresh: refresh, retryInterval: 250 * time.Millisecond}
}

func (l *routeEventListener) run(ctx context.Context) {
    backoff := l.retryInterval
    for {
        if ctx.Err() != nil {
            return
        }
        dialer := net.Dialer{Timeout: 200 * time.Millisecond}
        conn, err := dialer.DialContext(ctx, "unix", l.path)
        if err != nil {
            if ctx.Err() != nil {
                return
            }
            if !errors.Is(err, io.EOF) {
                slog.Debug("mlx route event socket unavailable, HTTP telemetry remains active", "error", err)
            }
            select {
            case <-ctx.Done():
                return
            case <-time.After(backoff):
            }
            if next := backoff * 2; next < 5*time.Second {
                backoff = next
            } else {
                backoff = 5 * time.Second
            }
            continue
        }
        backoff = l.retryInterval
        slog.Info("mlx route event listener connected", "socket", l.path)
        l.readEvents(ctx, conn)
        conn.Close()
        if ctx.Err() == nil {
            slog.Warn("mlx route event socket disconnected, retrying", "socket", l.path)
            select {
            case <-ctx.Done():
                return
            case <-time.After(backoff):
            }
        }
    }
}

func (l *routeEventListener) readEvents(ctx context.Context, conn net.Conn) {
    reader := bufio.NewReaderSize(conn, routeEventMaxLineBytes)
    var pending []byte
    for {
        if err := conn.SetReadDeadline(time.Now().Add(200 * time.Millisecond)); err != nil {
            return
        }
        line, err := reader.ReadBytes('\n')
        if len(pending)+len(line) > routeEventMaxLineBytes {
            slog.Warn("mlx route event exceeds line limit, reconnecting", "bytes", len(pending)+len(line))
            return
        }
        if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
            pending = append(pending, line...)
            select {
            case <-ctx.Done():
                return
            default:
                continue
            }
        }
        line = append(pending, line...)
        pending = nil
        if len(line) > 0 && (err == nil || errors.Is(err, io.EOF)) {
            var event struct {
                Event string `json:"event"`
            }
            if json.Unmarshal(line, &event) != nil {
                slog.Warn("invalid mlx route event JSON ignored")
            } else {
                switch event.Event {
                case "pressure_level_change", "kv_eviction", "model_reload":
                    slog.Info("mlx route transition received, refreshing telemetry", "event", event.Event)
                    l.refresh(event.Event)
                default:
                    slog.Debug("unknown mlx route event ignored", "event", event.Event)
                }
            }
        }
        if err != nil {
            if err != io.EOF && ctx.Err() == nil {
                slog.Warn("mlx route event read failed", "error", err)
            }
            return
        }
        if ctx.Err() != nil {
            return
        }
    }
}
