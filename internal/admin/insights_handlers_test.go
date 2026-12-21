package admin

import (
    "bytes"
    "encoding/json"
    "net/http"
    "net/http/httptest"
    "net/url"
    "reflect"
    "testing"

    "github.com/fusion-gateway/fusion-gateway/internal/insights"
)

func TestInsightsInvestigationTranslation(t *testing.T) {
    stream := true
    success := false
    tests := []struct {
        name string
        raw map[string]any
        want insights.SearchQuery
    }{
        {
            name: "absolute named timezone and generation",
            raw: map[string]any{"from": "2026-12-01T00:00:00Z", "to": "2026-12-01T01:00:00Z", "timezone": "America/New_York", "granularity": "minute", "population": "streaming_generation", "backend": "mlx-a", "backend_type": "local", "model": "qwen", "endpoint": "/v1/chat/completions", "scenario": "load", "is_stream": true, "is_success": false},
            want: insights.SearchQuery{From: "2026-12-01T00:00:00Z", To: "2026-12-01T01:00:00Z", Timezone: "America/New_York", Granularity: "minute", Population: insights.PopulationStreamingGeneration, Backend: "mlx-a", BackendType: "local", Model: "qwen", Endpoint: "/v1/chat/completions", Scenario: "load", IsStream: &stream, IsSuccess: &success},
        },
        {
            name: "fixed offset and ttft population",
            raw: map[string]any{"from": "2026-12-01T00:00:00+08:00", "to": "2026-12-01T01:00:00+08:00", "timezone": "+08:00", "granularity": "hour", "population": "generation_with_ttft"},
            want: insights.SearchQuery{From: "2026-12-01T00:00:00+08:00", To: "2026-12-01T01:00:00+08:00", Timezone: "+08:00", Granularity: "hour", Population: insights.PopulationGenerationWithTTFT},
        },
    }
    for _, test := range tests {
        t.Run(test.name, func(t *testing.T) {
            got, err := investigationSearchQuery(test.raw)
            if err != nil {
                t.Fatalf("unexpected translation error: %v", err)
            }
            if !reflect.DeepEqual(got, test.want) {
                t.Fatalf("translated query mismatch\ngot:  %#v\nwant: %#v", got, test.want)
            }
        })
    }
}

func TestInsightsInvestigationRejectsInvalidBeforeQuery(t *testing.T) {
    valid := func() map[string]any {
        return map[string]any{"from": "2026-12-01T00:00:00Z", "to": "2026-12-01T01:00:00Z", "timezone": "UTC", "granularity": "hour", "population": "generation"}
    }
    tests := []struct {
        name string
        mutate func(map[string]any)
    }{
        {"timezone", func(raw map[string]any) { raw["timezone"] = "Mars/Olympus" }},
        {"population", func(raw map[string]any) { raw["population"] = "all_gpu" }},
        {"equal bounds", func(raw map[string]any) { raw["to"] = raw["from"] }},
        {"over 31 days", func(raw map[string]any) { raw["to"] = "2027-01-02T00:00:01Z" }},
        {"non generation endpoint", func(raw map[string]any) { raw["endpoint"] = "/health" }},
        {"streaming population excludes non stream", func(raw map[string]any) { raw["population"] = "streaming_generation"; raw["is_stream"] = false }},
        {"ttft population excludes success false", func(raw map[string]any) { raw["population"] = "generation_with_ttft"; raw["is_success"] = false }},
    }
    for _, test := range tests {
        t.Run(test.name, func(t *testing.T) {
            raw := valid()
            test.mutate(raw)
            if _, err := investigationSearchQuery(raw); err == nil {
                t.Fatal("expected invalid investigation to be rejected before query execution")
            }
            body, err := json.Marshal(raw)
            if err != nil {
                t.Fatal(err)
            }
            h := &Handler{insights: &insights.Service{}}
            request := httptest.NewRequest(http.MethodPost, "/admin/api/insights/logs/search", bytes.NewReader(body))
            recorder := httptest.NewRecorder()
            h.handleInsightsLogSearch(recorder, request)
            if recorder.Code != http.StatusBadRequest {
                t.Fatalf("invalid request returned %d, want 400; body=%s", recorder.Code, recorder.Body.String())
            }
        })
    }
}

func TestInsightsInvestigationAnalyticalTranslation(t *testing.T) {
	query := url.Values{
		"from": {"2026-12-01T00:00:00Z"}, "to": {"2026-12-01T01:00:00Z"},
		"timezone": {"America/New_York"}, "granularity": {"minute"}, "population": {"streaming_generation"},
		"backend": {"mlx-a"}, "model": {"qwen"}, "is_stream": {"true"},
		"unsupported_filters": {"is_stream"},
	}
	got, unsupported, err := investigationFromValues(query, insights.PopulationGeneration)
	if err != nil {
		t.Fatal(err)
	}
	if got.Population != insights.PopulationGeneration || got.Filters.Backend != "mlx-a" || got.Filters.Model != "qwen" || got.Filters.IsStream != nil {
		t.Fatalf("fixed analytical investigation mismatch: %#v", got)
	}
	if !reflect.DeepEqual(unsupported, []string{"is_stream"}) {
		t.Fatalf("unsupported filters = %v", unsupported)
	}
}

func TestInsightsInvestigationAnalyticalHandlersRejectInvalidBeforeQuery(t *testing.T) {
    tests := []struct {
        name string
        path string
        handle http.HandlerFunc
    }{
        {"latency", "/admin/api/insights/latency", (&Handler{insights: &insights.Service{}}).handleInsightsLatency},
        {"timeline", "/admin/api/insights/timeline", (&Handler{insights: &insights.Service{}}).handleInsightsTimeline},
    }
    for _, test := range tests {
        t.Run(test.name, func(t *testing.T) {
            request := httptest.NewRequest(http.MethodGet, test.path+"?from=2026-12-01T00:00:00Z&to=2026-12-01T01:00:00Z&timezone=Mars/Olympus&granularity=hour", nil)
            recorder := httptest.NewRecorder()
            test.handle(recorder, request)
            if recorder.Code != http.StatusBadRequest {
                t.Fatalf("invalid investigation returned %d, want 400; body=%s", recorder.Code, recorder.Body.String())
            }
        })
    }
}

func TestMergeSupply(t *testing.T) {
    cases := []struct {
        name     string
        existing any
        want     []string
    }{
        {"no existing entry", nil, []string{"fusion-mlx"}},
        {"non-list existing", "cloud-a", []string{"fusion-mlx"}},
        {"existing preserved as fallback",
            []interface{}{"cloud-a", "cloud-b"},
            []string{"fusion-mlx", "cloud-a", "cloud-b"}},
        {"fusion-mlx not duplicated",
            []interface{}{"cloud-a", "fusion-mlx"},
            []string{"fusion-mlx", "cloud-a"}},
        {"empty strings dropped",
            []interface{}{"", "cloud-a"},
            []string{"fusion-mlx", "cloud-a"}},
        {"non-string entries dropped",
            []interface{}{42, "cloud-a"},
            []string{"fusion-mlx", "cloud-a"}},
    }
    for _, c := range cases {
        if got := mergeSupply(c.existing, "some-model"); !reflect.DeepEqual(got, c.want) {
            t.Errorf("%s: got %v want %v", c.name, got, c.want)
        }
    }
}
