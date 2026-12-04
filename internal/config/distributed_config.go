package config

import (
    "fmt"
    "net/url"
    "time"
)

// DistributedConfig (#772) is the distributed.* namespace: an optional
// engine-to-engine activation-transfer proxy for pipeline-parallel (PP)
// clusters. PP engines exchange b64 hidden states over
// /distributed/pipeline_step and /distributed/decode_step (fusion-mlx#1827
// part 2), but engines are loopback-only by design (fusion-mlx#1492 — they
// execute arbitrary local models and must never bind a network interface).
// This namespace gives a PP cluster a first-class route through the gateway
// (:11432) instead of one ssh tunnel per node pair, WITHOUT engines ever
// binding non-loopback: the gateway forwards /gw/distributed/{peer}/{rest}
// to the peer's {base_url}/distributed/{rest}.
//
// Fail-closed default: an empty Peers list registers no routes and the
// gateway behavior is byte-identical to pre-#772. Only explicitly
// allowlisted peers are reachable, and only the engines' /distributed/*
// surface — no other upstream path is proxied.
type DistributedConfig struct {
    // Peers is the explicit allowlist of upstream engines. Empty = the
    // /gw/distributed/ route group is not registered at all (default).
    Peers []DistributedPeerConfig `mapstructure:"peers"`
    // MaxBodyBytes caps the proxied request body — activations are b64
    // tensors (a 70B-layer hidden state is ~100s of KB at bf16; a
    // pipeline_step may batch several). Default 32 MiB.
    MaxBodyBytes int `mapstructure:"max_body_bytes"`
    // Timeout bounds the upstream request including body transfer. PP steps
    // are per-layer compute + transfer; the default 120s leaves headroom
    // for slow nodes without wedging gateway connections indefinitely.
    Timeout time.Duration `mapstructure:"timeout"`
}

// DistributedPeerConfig is one allowlisted engine peer (#772).
type DistributedPeerConfig struct {
    // Name is the peer's routing label: /gw/distributed/{name}/... Must be
    // non-empty, unique, and free of "/" (it is a single path segment).
    Name string `mapstructure:"name"`
    // BaseURL is the peer engine's loopback-rooted origin, e.g.
    // "http://127.0.0.1:11434". Only its /distributed/* surface is proxied.
    BaseURL string `mapstructure:"base_url"`
    // APIKeyRef is the NAME of an environment variable holding the peer's
    // engine API key — never the key itself. Resolved per-request (hot-reload
    // friendly, same convention as token-file secrets): a missing env var
    // fails the request with 503 rather than forwarding unauthenticated.
    // Empty = forward without upstream credentials (engines on a trusted
    // loopback/mesh may not require a key).
    APIKeyRef string `mapstructure:"api_key_ref"`
}

// validateDistributed (#772): repair-in-place defaults + structural sanity
// for the allowlist. Runs in config.Validate so a typo fails startup visibly
// instead of silently registering nothing (same contract as
// validateCorrelation / validateOps).
func validateDistributed(cfg *Config) error {
    d := &cfg.Distributed
    if d.MaxBodyBytes <= 0 {
        d.MaxBodyBytes = 32 << 20
    }
    if d.Timeout <= 0 {
        d.Timeout = 120 * time.Second
    }
    seen := make(map[string]bool, len(d.Peers))
    for i, p := range d.Peers {
        if p.Name == "" {
            return fmt.Errorf("distributed.peers[%d].name must be non-empty", i)
        }
        if seen[p.Name] {
            return fmt.Errorf("distributed.peers[%d].name %q is duplicated; peer names must be unique", i, p.Name)
        }
        seen[p.Name] = true
        u, err := url.Parse(p.BaseURL)
        if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
            return fmt.Errorf("distributed.peers[%d] (%s): base_url must be an absolute http(s) URL, got %q", i, p.Name, p.BaseURL)
        }
    }
    return nil
}
