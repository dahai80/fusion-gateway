package hardware

// #752 R3: speculative-decode series parsing from fusion-mlx /metrics.

import "testing"

func TestParsePrometheusMetrics_SpecSeries(t *testing.T) {
    body := `# HELP dspark_serve_accepted_total accepted tokens
# TYPE dspark_serve_accepted_total counter
dspark_serve_accepted_total{model="bge-m3"} 12
dspark_serve_accepted_total{model="qwen"} 8
dspark_serve_cycles_total 5
inkling2_serve_accepts_total 3
fusion_mlx_requests_total 100
unrelated_metric 1
`
    m := &HardwareMetrics{}
    parsePrometheusMetrics(body, m)

    if m.MLXRequestsTotal != 100 {
        t.Fatalf("requests total = %d", m.MLXRequestsTotal)
    }
    if m.SpecMetrics == nil {
        t.Fatalf("spec metrics nil, want parsed series")
    }
    if got := m.SpecMetrics["dspark_serve_accepted_total"]; got != 20 {
        t.Fatalf("dspark accepted sum = %v, want 20 (12+8 summed across labels)", got)
    }
    if got := m.SpecMetrics["dspark_serve_cycles_total"]; got != 5 {
        t.Fatalf("cycles = %v, want 5", got)
    }
    if got := m.SpecMetrics["inkling2_serve_accepts_total"]; got != 3 {
        t.Fatalf("inkling accepts = %v, want 3", got)
    }
    if _, ok := m.SpecMetrics["unrelated_metric"]; ok {
        t.Fatalf("unrelated metric leaked into spec map")
    }
}

func TestParsePrometheusMetrics_NoSpecSeries(t *testing.T) {
    m := &HardwareMetrics{}
    parsePrometheusMetrics("fusion_mlx_requests_total 7\n", m)
    if len(m.SpecMetrics) != 0 {
        t.Fatalf("spec metrics = %v, want empty", m.SpecMetrics)
    }
}
