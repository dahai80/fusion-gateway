package realtime

import (
    "context"
    "io"
    "log/slog"
    "net/http"
    "net/url"
    "sync"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/adapter"
    "github.com/fusion-gateway/fusion-gateway/internal/safego"
    "github.com/gorilla/websocket"
)

var upgrader = websocket.Upgrader{
    ReadBufferSize:  4096,
    WriteBufferSize: 4096,
    CheckOrigin: func(r *http.Request) bool {
        return true
    },
}

type Proxy struct {
    dialer           *websocket.Dialer
    routeHeader      string
    routeHeaderValue string
    maxMsgMB         int
}

func NewProxy(routeHeader, routeHeaderValue string, maxMsgMB int) *Proxy {
    return &Proxy{
        dialer: &websocket.Dialer{
            HandshakeTimeout: 10 * time.Second,
        },
        routeHeader:      routeHeader,
        routeHeaderValue: routeHeaderValue,
        maxMsgMB:         maxMsgMB,
    }
}

func (p *Proxy) UpgradeAndProxy(w http.ResponseWriter, r *http.Request, backendURL string, apiKey string) {
    clientConn, err := upgrader.Upgrade(w, r, nil)
    if err != nil {
        slog.Error("realtime: websocket upgrade failed", "error", err)
        return
    }
    defer clientConn.Close()

    requestHeader := http.Header{}
    if apiKey != "" {
        requestHeader.Set("Authorization", "Bearer "+apiKey)
    }
    if p.routeHeader != "" && p.routeHeaderValue != "" {
        requestHeader.Set(p.routeHeader, p.routeHeaderValue)
    }

    for key, vals := range r.Header {
        switch key {
        case "Upgrade", "Connection", "Sec-Websocket-Key", "Sec-Websocket-Version",
            "Sec-Websocket-Extensions", "Sec-Websocket-Protocol":
        default:
            for _, v := range vals {
                requestHeader.Add(key, v)
            }
        }
    }

    ctx := adapter.WithFusionHeaders(r.Context(), r)
    outbound := r.Clone(ctx)
    outbound.Header = requestHeader
    if backend, parseErr := url.Parse(backendURL); parseErr == nil {
        outbound.URL = backend
    }
    adapter.InjectFusionHeaders(ctx, outbound)

    backendConn, resp, err := p.dialer.DialContext(ctx, backendURL, requestHeader)
    if err != nil {
        slog.Error("realtime: backend dial failed", "backend_url", backendURL, "error", err)
        if resp != nil {
            // #169: on a failed handshake gorilla/websocket still returns a
            // non-nil response (e.g. 401/403) whose body must be drained and
            // closed, or the underlying connection leaks per failed upgrade.
            io.Copy(io.Discard, resp.Body)
            resp.Body.Close()
            errMsg := map[string]interface{}{
                "type":  "error",
                "error": map[string]string{"message": "backend connection failed"},
            }
            _ = clientConn.WriteJSON(errMsg)
        }
        return
    }
    defer backendConn.Close()

    slog.Info("realtime: proxy established",
        "client", r.RemoteAddr,
        "backend", backendURL,
    )

    ctx, cancel := context.WithCancel(r.Context())
    defer cancel()

    var once sync.Once
    closeBoth := func() {
        once.Do(func() {
            cancel()
            clientConn.Close()
            backendConn.Close()
        })
    }

    // B9: relay is a long-lived websocket pump (runs until one side closes).
    // A bare `go` with no panic recovery would, on a panic in the read/write
    // loop, crash only that goroutine silently — the peer's relay would hang
    // waiting on a dead pipe. safego recovers + logs so closeBoth still fires.
    safego.Go("realtime_relay_client_to_backend", func() {
        p.relay(ctx, "client_to_backend", clientConn, backendConn, closeBoth)
    })
    p.relay(ctx, "backend_to_client", backendConn, clientConn, closeBoth)
}

func (p *Proxy) relay(ctx context.Context, direction string, src *websocket.Conn, dst *websocket.Conn, onClose func()) {
    defer onClose()

    // R1 fix: configurable read limit, default 4MB
    readLimit := int64(4) << 20 // 4MB default
    if p.maxMsgMB > 0 {
        readLimit = int64(p.maxMsgMB) << 20
    }
    src.SetReadLimit(readLimit)

    for {
        select {
        case <-ctx.Done():
            return
        default:
        }

        msgType, data, err := src.ReadMessage()
        if err != nil {
            if websocket.IsUnexpectedCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway) {
                slog.Warn("realtime: read error",
                    "direction", direction,
                    "error", err,
                )
            }
            return
        }

        if err := dst.WriteMessage(msgType, data); err != nil {
            slog.Warn("realtime: write error",
                "direction", direction,
                "error", err,
            )
            return
        }
    }
}
