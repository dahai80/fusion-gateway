package config

import "testing"

// gateway#787: Claude Code's 1M-context beta path appends "[1m]" to the
// model id; ResolveModel must strip it so every chat plane routes the base
// id while Requested keeps the raw client form for ModelMapped tracing.
func TestResolveModelStrips1MSuffix(t *testing.T) {
    tests := []struct {
        name string
        raw  string
        want string
        hops int
    }{
        {"suffix stripped", "glm-5[1m]", "glm-5", 1},
        {"plain id untouched", "glm-5", "glm-5", 0},
        {"bare suffix marker untouched", "[1m]", "[1m]", 0},
        {"unrelated bracket id untouched", "glm-5[100k]", "glm-5[100k]", 0},
    }
    for _, tc := range tests {
        t.Run(tc.name, func(t *testing.T) {
            res := ResolveModel(tc.raw, map[string]BackendConfig{}, ModelsConfig{})
            if res.Bare != tc.want {
                t.Fatalf("Bare = %q, want %q", res.Bare, tc.want)
            }
            if tc.raw != "[1m]" && res.Requested != tc.raw {
                t.Fatalf("Requested = %q, want raw %q", res.Requested, tc.raw)
            }
            if len(res.AliasHops) != tc.hops {
                t.Fatalf("AliasHops = %v, want %d hops", res.AliasHops, tc.hops)
            }
        })
    }
}

// The suffix strip must run BEFORE alias expansion so "glm-5[1m]" resolves
// through an alias registered on the base id.
func TestResolveModel1MSuffixThenAlias(t *testing.T) {
    models := ModelsConfig{Aliases: map[string]string{"glm-5": "zhipu/glm-5"}}
    res := ResolveModel("glm-5[1m]", map[string]BackendConfig{"zhipu": {Type: "zhipu"}}, models)
    if res.Bare != "glm-5" {
        t.Fatalf("Bare = %q, want glm-5", res.Bare)
    }
    if res.Backend != "zhipu" {
        t.Fatalf("Backend = %q, want zhipu", res.Backend)
    }
    if res.Requested != "glm-5[1m]" {
        t.Fatalf("Requested = %q, want glm-5[1m]", res.Requested)
    }
}
