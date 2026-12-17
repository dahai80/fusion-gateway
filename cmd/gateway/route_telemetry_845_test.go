package main

import (
    "context"
    "encoding/binary"
    "fmt"
    "net"
    "net/http"
    "net/http/httptest"
    "os"
    "path/filepath"
    "sync/atomic"
    "testing"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/adapter"
    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/hardware"
)

func Test845ModelReloadRefreshesProviderModelSet(t *testing.T) {
    socketPath := fmt.Sprintf("/tmp/fg845-%d.sock", time.Now().UnixNano())
    server, err := net.Listen("unix", socketPath)
    if err != nil {
        t.Fatal(err)
    }
    defer server.Close()
    var model atomic.Value
    model.Store("old-model")
    backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        switch r.URL.Path {
        case "/v1/models":
            _, _ = fmt.Fprintf(w, `{"data":[{"id":%q}]}`, model.Load())
        case "/health":
            _, _ = fmt.Fprintf(w, `{"loaded_models":[%q]}`, model.Load())
        default:
            http.NotFound(w, r)
        }
    }))
    defer backend.Close()
    backendCfg := config.BackendConfig{Type: "fusion-mlx", Enabled: true, BaseURL: backend.URL, Timeout: time.Second}
    provider := adapter.NewFusionMLXProvider(backendCfg, config.RoutingConfig{})
    path := filepath.Join(t.TempDir(), "route.bin")
    buf := make([]byte, 128)
    binary.LittleEndian.PutUint32(buf[0:4], 0x464D5253)
    binary.LittleEndian.PutUint32(buf[4:8], 1)
    binary.LittleEndian.PutUint64(buf[8:16], 2)
    binary.LittleEndian.PutUint64(buf[16:24], 1)
    binary.LittleEndian.PutUint32(buf[68:72], 32)
    if err := os.WriteFile(path, buf, 0o600); err != nil {
        t.Fatal(err)
    }
    reader, err := hardware.OpenRouteShmReader(path)
    if err != nil {
        t.Fatal(err)
    }
    snapshot, err := reader.ReadSnapshot()
    reader.Close()
    if err != nil {
        t.Fatal(err)
    }
    binary.LittleEndian.PutUint64(buf[16:24], snapshot.MonotonicNS)
    if err := os.WriteFile(path, buf, 0o600); err != nil {
        t.Fatal(err)
    }
    cfg := &config.HardwareConfig{}
    cfg.Enabled = true
    collector := hardware.NewCollector(cfg)
    if err := collector.ConfigureRouteTelemetry(config.RouteTelemetryConfig{SHMEnabled: true, StaleMS: 250}, path, socketPath); err != nil {
        t.Fatal(err)
    }
    collector.Start(context.Background())
    wireRouteModelReload(func() *adapter.FusionMLXProvider { return provider }, collector)
    defer collector.Stop()
    conn, err := server.Accept()
    if err != nil {
        t.Fatal(err)
    }
    model.Store("new-model")
    if _, err := conn.Write([]byte("{\"event\":\"model_reload\"}\n")); err != nil {
        t.Fatal(err)
    }
    deadline := time.Now().Add(2 * time.Second)
    for time.Now().Before(deadline) {
        if provider.ModelSet()["new-model"] {
            conn.Close()
            return
        }
        time.Sleep(time.Millisecond)
    }
    conn.Close()
    t.Fatalf("model_reload did not refresh authoritative model registry: %+v", provider.ModelSet())
}
