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
    // #1028: 2 terminal aliases + 2 slash-form twins = 4.
    if added != 4 {
        t.Fatalf("expected 4 aliases added, got %d: %v", added, m)
    }
    if !m["Qwen3-32B-4bit"] || !m["baz"] {
        t.Fatalf("terminal aliases missing: %v", m)
    }
    if !m["mlx-community/Qwen3-32B-4bit"] || !m["foo/bar/baz"] {
        t.Fatalf("slash-form twins missing: %v", m)
    }
    if !m["mlx-community--Qwen3-32B-4bit"] || !m["plain-id"] {
        t.Fatalf("original listing ids must survive: %v", m)
    }
}

// #1028: slash-form twins of listing ids register as alias membership keys
// too — fusion-mlx serves "/"-spelled ids natively, but the router's
// servable set was dash-form only, so streaming/non-stream chat requests
// spelling the id like a HF repo id were rejected 404 before the adapter
// could canonicalize them.
func Test1028_RegisterListingAliases_SlashTwins(t *testing.T) {
    m := map[string]bool{
        "mlx-community--Qwen3-32B-4bit": true,
        "foo--bar--baz":                 true,
        "plain-id":                      true,
        "x--":                           true,
    }
    added := registerListingAliases(m)
    // terminal aliases: Qwen3-32B-4bit, baz; slash twins:
    // mlx-community/Qwen3-32B-4bit, foo/bar/baz ("x--" → "x/" skipped as
    // trailing-separator residue; "plain-id" has no separator).
    if added != 4 {
        t.Fatalf("expected 4 aliases added, got %d: %v", added, m)
    }
    if !m["mlx-community/Qwen3-32B-4bit"] || !m["foo/bar/baz"] {
        t.Fatalf("slash-form twins missing: %v", m)
    }
    if m["x/"] {
        t.Fatalf("trailing-separator slash twin must be skipped: %v", m)
    }
}

// #1028: canonicalizeModelID rewrites a slash-form id to its dash-form
// engine-canonical twin when that twin is resident.
func Test1028_CanonicalizeSlashForm(t *testing.T) {
    p := &FusionMLXProvider{}
    p.modelInfos.Store(map[string]ModelInfo{
        "mlx-community--Qwen3-32B-4bit": {ID: "mlx-community--Qwen3-32B-4bit"},
    })
    if got := p.canonicalizeModelID("mlx-community/Qwen3-32B-4bit"); got != "mlx-community--Qwen3-32B-4bit" {
        t.Fatalf("slash-form id not canonicalized: %q", got)
    }
}

func Test761_RegisterListingAliases_CollisionAndEmpty(t *testing.T) {
    m := map[string]bool{
        "repo--shared":  true,
        "other--shared": true,
        "x--":           true,
    }
    added := registerListingAliases(m)
    // deterministic first-wins: exactly one "shared" terminal alias (sorted
    // order), trailing "--" contributes no empty alias or slash twin.
    // #1028: the two unambiguous slash twins add 2 more.
    if added != 3 {
        t.Fatalf("expected 3 aliases from collision set, got %d: %v", added, m)
    }
    if !m["shared"] {
        t.Fatalf("first-wins alias missing: %v", m)
    }
    if !m["repo/shared"] || !m["other/shared"] {
        t.Fatalf("slash twins missing: %v", m)
    }
    if m["x/"] {
        t.Fatalf("trailing-separator slash twin must be skipped: %v", m)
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
