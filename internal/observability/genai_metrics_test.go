package observability

import (
    "strings"
    "testing"
)

// genAITokensValue reads the current counter value for one attribute tuple
// from the package registry (testutil would add go.mod test-only requires).
func genAITokensValue(t *testing.T, system, model, tokenType string) float64 {
    t.Helper()
    mfs, err := registry.Gather()
    if err != nil {
        t.Fatalf("gather: %v", err)
    }
    for _, mf := range mfs {
        if mf.GetName() != "fusion_gateway_gen_ai_tokens_total" {
            continue
        }
        for _, m := range mf.GetMetric() {
            labels := map[string]string{}
            for _, lp := range m.GetLabel() {
                labels[lp.GetName()] = lp.GetValue()
            }
            if labels["gen_ai_system"] == system &&
                labels["gen_ai_request_model"] == model &&
                labels["gen_ai_token_type"] == tokenType {
                return m.GetCounter().GetValue()
            }
        }
    }
    return 0
}

// #898: the GenAI semantic-convention token counter must join fusion-mlx /
// fusion-supervisor dashboards by convention — attribute names pinned here.

func TestRecordGenAITokens_CountsAndSkipsNonPositive(t *testing.T) {
    before := genAITokensValue(t, "fusion-mlx", "glm-5.3-flash", "input")
    RecordGenAITokens("fusion-mlx", "glm-5.3-flash", "input", 0)
    RecordGenAITokens("fusion-mlx", "glm-5.3-flash", "output", -3)
    if got := genAITokensValue(t, "fusion-mlx", "glm-5.3-flash", "input"); got != before {
        t.Fatalf("non-positive counts must not create series: before=%v after=%v", before, got)
    }
    RecordGenAITokens("fusion-mlx", "glm-5.3-flash", "input", 12)
    if got := genAITokensValue(t, "fusion-mlx", "glm-5.3-flash", "input"); got != before+12 {
        t.Fatalf("want +%d, got %v", 12, got)
    }
}

func TestGenAISystemForBackend(t *testing.T) {
    cases := map[string]string{
        "local":   "fusion-mlx",
        "cluster": "fusion-cluster",
        "cloud":   "cloud",
    }
    for backend, want := range cases {
        if got := GenAISystemForBackend(backend); got != want {
            t.Fatalf("backend %q: want %q, got %q", backend, want, got)
        }
    }
}

func TestGenAITokensCounterExposed(t *testing.T) {
    RecordGenAITokens("test-system", "test-model", "input", 5)
    mfs, err := registry.Gather()
    if err != nil {
        t.Fatalf("gather: %v", err)
    }
    found := false
    for _, mf := range mfs {
        if strings.Contains(mf.GetName(), "gen_ai_tokens_total") {
            found = true
        }
    }
    if !found {
        t.Fatal("gen_ai_tokens_total not exposed by the registry")
    }
}
