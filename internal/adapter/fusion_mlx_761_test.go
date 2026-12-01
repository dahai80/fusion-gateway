package adapter

import (
    "strings"
    "testing"
)

// #761: terminal "--"-segments of listing ids register as alias membership
// keys so the router's servable set matches what fusion-mlx actually serves.
func Test761_RegisterListingAliases(t *testing.T) {
    m := map[string]bool{
        "mlx-community--Qwen3-32B-4bit": true,
        "foo--bar--baz":                 true,
        "plain-id":                      true,
    }
    added := registerListingAliases(m)
    if added != 2 {
        t.Fatalf("expected 2 aliases added, got %d: %v", added, m)
    }
    if !m["Qwen3-32B-4bit"] || !m["baz"] {
        t.Fatalf("terminal aliases missing: %v", m)
    }
    if !m["mlx-community--Qwen3-32B-4bit"] || !m["plain-id"] {
        t.Fatalf("original listing ids must survive: %v", m)
    }
}

func Test761_RegisterListingAliases_CollisionAndEmpty(t *testing.T) {
    m := map[string]bool{
        "repo--shared":  true,
        "other--shared": true,
        "x--":           true,
    }
    added := registerListingAliases(m)
    // deterministic first-wins: exactly one "shared" alias (sorted order),
    // trailing "--" contributes no empty alias.
    if added != 1 {
        t.Fatalf("expected 1 alias from collision set, got %d: %v", added, m)
    }
    if !m["shared"] {
        t.Fatalf("first-wins alias missing: %v", m)
    }
}

// #761: canonicalizeModelID resolves a unique bare alias to the canonical
// listing id (double-load hazard, same class as #501); ambiguous or unknown
// ids pass through untouched.
func Test761_CanonicalizeAlias(t *testing.T) {
    p := &FusionMLXProvider{}
    p.modelInfos.Store(map[string]ModelInfo{
        "mlx-community--Qwen3-32B-4bit": {ID: "mlx-community--Qwen3-32B-4bit"},
        "mlx-community--Other-8B":       {ID: "mlx-community--Other-8B"},
    })
    if got := p.canonicalizeModelID("Qwen3-32B-4bit"); got != "mlx-community--Qwen3-32B-4bit" {
        t.Fatalf("alias not resolved: %q", got)
    }
    if got := p.canonicalizeModelID("mlx-community--Qwen3-32B-4bit"); got != "mlx-community--Qwen3-32B-4bit" {
        t.Fatalf("canonical id must pass through: %q", got)
    }
    if got := p.canonicalizeModelID("totally-unknown"); got != "totally-unknown" {
        t.Fatalf("unknown id must pass through: %q", got)
    }
    p.modelInfos.Store(map[string]ModelInfo{
        "repoA--dup": {ID: "repoA--dup"},
        "repoB--dup": {ID: "repoB--dup"},
    })
    if got := p.canonicalizeModelID("dup"); got != "dup" {
        t.Fatalf("ambiguous alias must pass through: %q", got)
    }
    if got := p.canonicalizeModelID("mlx-community--Qwen3-32B-4bit/other"); !strings.Contains(got, "/") {
        t.Fatalf("slash-form unknown must pass through: %q", got)
    }
}
