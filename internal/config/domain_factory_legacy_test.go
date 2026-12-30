package config

import (
	"strings"
	"testing"
)

// The daemon repo renamed factory-ai -> domain-factory (2026-12-30) and the
// config namespace followed. A legacy top-level `factory_ai:` section must
// fail the load loudly instead of silently configuring nothing (fail-visible,
// consistent with the gateway's config-validation style).
func TestLegacyFactoryAIKeyRejected(t *testing.T) {
	err := rejectLegacyFactoryAIKey(map[string]any{
		"server":         map[string]any{"port": 11432},
		"factory_ai":     map[string]any{"base_url": "http://127.0.0.1:11519"},
		"domain-factory": map[string]any{"url": "http://127.0.0.1:11519"},
	})
	if err == nil {
		t.Fatal("legacy factory_ai key must be rejected")
	}
	if !strings.Contains(err.Error(), "domain_factory") {
		t.Fatalf("error must point at the new namespace, got: %v", err)
	}
}

func TestLegacyFactoryAIKeyAbsent_ok(t *testing.T) {
	cases := []map[string]any{
		{"server": map[string]any{"port": 11432}},
		{"server": map[string]any{"port": 11432}, "domain_factory": map[string]any{"base_url": "http://127.0.0.1:11519"}},
		nil,
	}
	for i, settings := range cases {
		if err := rejectLegacyFactoryAIKey(settings); err != nil {
			t.Fatalf("case %d: unexpected error: %v", i, err)
		}
	}
}
