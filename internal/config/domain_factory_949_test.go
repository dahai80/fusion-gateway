package config

import "testing"

// Test949_FactoryAIValidateRejectsNonLoopback (#949): loopback-only is the
// domain-factory daemon's invariant; validate refuses a remote base_url at
// load/reload instead of letting the gateway become the bypass.
func Test949_FactoryAIValidateRejectsNonLoopback(t *testing.T) {
	cfg := DefaultConfig()
	if err := validate(&cfg); err != nil {
		t.Fatalf("unset domain_factory must validate: %v", err)
	}
	cfg.DomainFactory = DomainFactoryConfig{BaseURL: "http://127.0.0.1:11519"}
	if err := validate(&cfg); err != nil {
		t.Fatalf("loopback base_url must validate: %v", err)
	}
	cfg.DomainFactory = DomainFactoryConfig{BaseURL: "http://localhost:11519"}
	if err := validate(&cfg); err != nil {
		t.Fatalf("localhost base_url must validate: %v", err)
	}
	for _, bad := range []string{"http://10.1.2.3:11519", "http://factory.internal:11519", "not-a-url"} {
		cfg.DomainFactory = DomainFactoryConfig{BaseURL: bad}
		if err := validate(&cfg); err == nil {
			t.Fatalf("base_url %q must be rejected", bad)
		}
	}
}

func Test949_IsLoopbackBaseURL(t *testing.T) {
	for _, ok := range []string{"http://127.0.0.1:11519", "http://[::1]:11519", "http://localhost:11519"} {
		if !IsLoopbackBaseURL(ok) {
			t.Fatalf("%q should be loopback", ok)
		}
	}
	for _, bad := range []string{"", "http://10.0.0.1:11519", "not-a-url", "http://[fe80::1]:11519"} {
		if IsLoopbackBaseURL(bad) {
			t.Fatalf("%q should not be loopback", bad)
		}
	}
}
