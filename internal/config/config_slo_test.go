package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeInsightsSLOConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestInsightsSLONoConfigurationIsNotConfigured(t *testing.T) {
	cfg, err := Load(writeInsightsSLOConfig(t, "server:\n  port: 11432\n"))
	if err != nil {
		t.Fatal(err)
	}
	slo := cfg.Config.Insights.SLO
	if slo.TTFT != nil || slo.TPOT != nil || slo.EndToEnd != nil {
		t.Fatalf("SLO defaults must be unconfigured: %+v", slo)
	}
}

func TestInsightsSLOValidation(t *testing.T) {
	cases := map[string]string{
		"negative target":       "insights:\n  slo:\n    ttft:\n      target_ms: -1\n      attainment_pct: 95\n",
		"zero target":           "insights:\n  slo:\n    ttft:\n      target_ms: 0\n      attainment_pct: 95\n",
		"nan target":            "insights:\n  slo:\n    ttft:\n      target_ms: .nan\n      attainment_pct: 95\n",
		"missing attainment":    "insights:\n  slo:\n    ttft:\n      target_ms: 500\n",
		"missing single stream": "insights:\n  slo:\n    ttft:\n      target_ms: 500\n      attainment_pct: 95\n",
		"negative attainment":   "insights:\n  slo:\n    ttft:\n      target_ms: 500\n      attainment_pct: -1\n",
		"high attainment":       "insights:\n  slo:\n    ttft:\n      target_ms: 500\n      attainment_pct: 101\n",
		"mixed explicit stream": "insights:\n  slo:\n    ttft:\n      target_ms: 500\n      attainment_pct: 95\n      streaming: true\n    tpot:\n      target_ms: 20\n      attainment_pct: 95\n      streaming: false\n",
		"mixed implicit stream": "insights:\n  slo:\n    ttft:\n      target_ms: 500\n      attainment_pct: 95\n    tpot:\n      target_ms: 20\n      attainment_pct: 95\n      streaming: false\n",
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Load(writeInsightsSLOConfig(t, body))
			if err == nil || !strings.Contains(err.Error(), "insights.slo") {
				t.Fatalf("invalid SLO must name insights.slo: %v", err)
			}
		})
	}
}

func TestInsightsSLOAcceptsExplicitIndependentThresholds(t *testing.T) {
	cfg, err := Load(writeInsightsSLOConfig(t, "insights:\n  slo:\n    ttft:\n      target_ms: 500\n      attainment_pct: 95\n      streaming: true\n    tpot:\n      target_ms: 20\n      attainment_pct: 90\n      streaming: true\n    end_to_end:\n      target_ms: 2000\n      attainment_pct: 99\n      streaming: true\n"))
	if err != nil {
		t.Fatal(err)
	}
	slo := cfg.Config.Insights.SLO
	if slo.TTFT == nil || slo.TTFT.TargetMS != 500 || slo.TTFT.AttainmentPct == nil || *slo.TTFT.AttainmentPct != 95 || slo.TTFT.Streaming == nil || !*slo.TTFT.Streaming {
		t.Fatalf("TTFT configuration changed: %+v", slo.TTFT)
	}
	if slo.TPOT == nil || slo.TPOT.TargetMS != 20 || *slo.TPOT.AttainmentPct != 90 || slo.EndToEnd == nil || slo.EndToEnd.TargetMS != 2000 || *slo.EndToEnd.AttainmentPct != 99 {
		t.Fatalf("independent thresholds changed: %+v", slo)
	}
}

func TestInsightsSLOReloadReplacesCompleteSnapshot(t *testing.T) {
	path := writeInsightsSLOConfig(t, "insights:\n  slo:\n    ttft:\n      target_ms: 500\n      attainment_pct: 95\n      streaming: false\n")
	snapshot, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Config.Insights.SLO.TTFT == nil {
		t.Fatal("initial TTFT threshold missing")
	}
	if err := os.WriteFile(path, []byte("server:\n  port: 11432\n"), 0600); err != nil {
		t.Fatal(err)
	}
	reloaded, err := Reload(path)
	if err != nil {
		t.Fatal(err)
	}
	slo := reloaded.Config.Insights.SLO
	if slo.TTFT != nil || slo.TPOT != nil || slo.EndToEnd != nil {
		t.Fatalf("removed thresholds survived reload: %+v", slo)
	}
	invalid := "insights:\n  slo:\n    tpot:\n      target_ms: 0\n      attainment_pct: 95\n"
	if err := os.WriteFile(path, []byte(invalid), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Reload(path); err == nil || !strings.Contains(err.Error(), "insights.slo") {
		t.Fatalf("invalid reload must fail before publication: %v", err)
	}
}
