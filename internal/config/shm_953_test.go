package config

// #953: shm (fusion-shm anchor) config validation.

import "testing"

func Test953_ShmValidation(t *testing.T) {
    cfg := DefaultConfig()
    cfg.Shm.Enabled = true
    cfg.Shm.SocketPath = ""
    if err := validate(&cfg); err == nil {
        t.Fatalf("enabled shm without socket_path must fail")
    }

    cfg = DefaultConfig()
    cfg.Shm.Enabled = true
    cfg.Shm.SocketPath = "/tmp/fshm.sock"
    cfg.Shm.LeaseTTLMS = 0
    if err := validate(&cfg); err == nil {
        t.Fatalf("enabled shm with zero lease_ttl_ms must fail")
    }

    cfg = DefaultConfig()
    cfg.Shm.Enabled = true
    cfg.Shm.SocketPath = "/tmp/fshm.sock"
    cfg.Shm.LeaseTTLMS = 3000
    if err := validate(&cfg); err != nil {
        t.Fatalf("valid shm config must pass: %v", err)
    }

    cfg = DefaultConfig()
    if err := validate(&cfg); err != nil {
        t.Fatalf("disabled shm defaults must validate: %v", err)
    }
    if cfg.Shm.LeaseTTLMS != 3000 {
        t.Fatalf("default lease_ttl_ms must be 3000, got %d", cfg.Shm.LeaseTTLMS)
    }
    if cfg.Shm.Enabled {
        t.Fatalf("shm must default to disabled")
    }
}
