package server

import (
    "sync"
    "testing"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
)

func TestResolveShellUpstream_ConcurrentConfigReload(t *testing.T) {
    s := newShellTestServer(t, false)
    stop := make(chan struct{})
    var writers sync.WaitGroup
    writers.Add(1)
    go func() {
        defer writers.Done()
        for i := 0; ; i++ {
            select {
            case <-stop:
                return
            default:
            }
            next := &config.ConfigSnapshot{Config: config.DefaultConfig()}
            next.Config.Shell.Modules = map[string]config.ShellModuleConfig{
                "fusion-mlx": {Upstream: "http://127.0.0.1:11434", APIKey: "rotated"},
            }
            s.cfgMu.Lock()
            s.cfg = next
            s.cfgMu.Unlock()
        }
    }()
    for i := 0; i < 1000; i++ {
        s.resolveShellUpstream("fusion-mlx")
    }
    close(stop)
    writers.Wait()
}
