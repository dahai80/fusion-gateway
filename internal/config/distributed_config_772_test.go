package config

import (
    "strings"
    "testing"
    "time"
)

// validateDistributed772 aliases the #772 validator for table-style tests.
func validateDistributed772(cfg *Config) error {
    return validateDistributed(cfg)
}

// Test772_ValidateDistributed: structural rejects fail config validation.
func Test772_ValidateDistributed(t *testing.T) {
    cfg := DefaultConfig()
    cfg.Distributed.Peers = []DistributedPeerConfig{
        {Name: "a", BaseURL: "http://127.0.0.1:1"},
        {Name: "a", BaseURL: "http://127.0.0.1:2"},
    }
    if err := validateDistributed(&cfg); err == nil || !strings.Contains(err.Error(), "duplicated") {
        t.Fatalf("duplicate peer name not rejected: %v", err)
    }

    cfg.Distributed.Peers = []DistributedPeerConfig{
        {Name: "b", BaseURL: "ftp://x"},
    }
    if err := validateDistributed(&cfg); err == nil || !strings.Contains(err.Error(), "http(s)") {
        t.Fatalf("non-http base_url not rejected: %v", err)
    }

    cfg.Distributed.Peers = []DistributedPeerConfig{
        {Name: "c", BaseURL: "http://127.0.0.1:11434"},
    }
    if err := validateDistributed(&cfg); err != nil {
        t.Fatalf("valid peers rejected: %v", err)
    }
    if cfg.Distributed.MaxBodyBytes != 32<<20 || cfg.Distributed.Timeout != 120*time.Second {
        t.Fatalf("defaults not applied: max_body_bytes=%d timeout=%s", cfg.Distributed.MaxBodyBytes, cfg.Distributed.Timeout)
    }
}

