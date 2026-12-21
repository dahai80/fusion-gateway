package insights

import "testing"

// TestPricing_LongestPrefixWins pins the match rule: longest model-name
// prefix wins regardless of map order ("glm-4.5" beats "glm" for
// "glm-4.5-air"). No entry reports ok=false.
func TestPricing_LongestPrefixWins(t *testing.T) {
	p := map[string]ModelPrice{
		"glm":     {InputPerMTok: 1, OutputPerMTok: 2},
		"glm-4.5": {InputPerMTok: 3, OutputPerMTok: 4},
		"kimi":    {InputPerMTok: 5},
	}
	if got, ok := priceFor(p, "glm-4.5-air"); !ok || got.InputPerMTok != 3 || got.OutputPerMTok != 4 {
		t.Fatalf("glm-4.5-air = %v ok=%v, want {3 4} true", got, ok)
	}
	if got, ok := priceFor(p, "glm-5"); !ok || got.InputPerMTok != 1 {
		t.Fatalf("glm-5 = %v ok=%v, want glm entry", got, ok)
	}
	if got, ok := priceFor(p, "kimi-k2"); !ok || got.OutputPerMTok != 0 {
		t.Fatalf("kimi-k2 = %v ok=%v, want kimi entry with zero output", got, ok)
	}
	if _, ok := priceFor(p, "qwen3"); ok {
		t.Fatal("unmatched model must report ok=false")
	}
	if _, ok := priceFor(nil, "glm-5"); ok {
		t.Fatal("empty pricing table must report ok=false")
	}
}

// TestPricing_CostComputation pins the current-price estimate formula and
// keeps unpriced estimates unknown rather than mixing in recorded cost.
func TestPricing_CostComputation(t *testing.T) {
	p := map[string]ModelPrice{"glm-5": {InputPerMTok: 1, OutputPerMTok: 3}}
	inputTokens, outputTokens := int64(2_000_000), int64(1_000_000)
	estimate := newCurrentPriceEstimate(p)
	estimate.add(p, "glm-5", &inputTokens, &outputTokens, 1)
	if estimate.Total == nil || *estimate.Total != 5 {
		t.Fatalf("priced estimate = %v, want 5", estimate.Total)
	}
	unmatched := newCurrentPriceEstimate(p)
	unmatched.add(p, "qwen3", &inputTokens, &outputTokens, 1)
	if unmatched.Total != nil || unmatched.UnmatchedRows != 1 {
		t.Fatalf("unpriced estimate = %v unmatched=%d, want nil and 1", unmatched.Total, unmatched.UnmatchedRows)
	}
}
