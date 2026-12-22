package admin

import (
	"encoding/json"
	"testing"
)

func TestReplayNormalize_UsesStoredEndpoint(t *testing.T) {
	cases := []struct {
		name     string
		body     string
		endpoint string
	}{
		{"chat", `{"model":"m","messages":[]}`, "/v1/chat/completions"},
		{"embedding shape stays on stored endpoint", `{"model":"m","input":"hi"}`, "/v1/embeddings"},
		{"custom stored endpoint", `{"model":"m","input":"hi"}`, "/v1/audio/speech"},
	}
	for _, test := range cases {
		out, endpoint, err := replayNormalize([]byte(test.body), test.endpoint)
		if err != nil {
			t.Fatalf("%s: %v", test.name, err)
		}
		if endpoint != test.endpoint {
			t.Fatalf("%s: endpoint = %s, want %s", test.name, endpoint, test.endpoint)
		}
		var body map[string]any
		if err := json.Unmarshal(out, &body); err != nil {
			t.Fatal(err)
		}
		if body["stream"] != false {
			t.Fatalf("%s: replay must force non-stream", test.name)
		}
	}
}

func TestReplayNormalize_ChatForcesNonStreamAndStripsCreds(t *testing.T) {
	in := []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}],"stream":true,"api_key":"sk-leak","password":"p"}`)
	out, _, err := replayNormalize(in, "/v1/chat/completions")
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatalf("normalized body not JSON: %v", err)
	}
	if v, _ := m["stream"].(bool); v {
		t.Fatalf("stream must be forced false, got %v", m["stream"])
	}
	for _, k := range []string{"api_key", "password"} {
		if _, ok := m[k]; ok {
			t.Fatalf("credential field %s must be stripped", k)
		}
	}
	if _, ok := m["messages"]; !ok {
		t.Fatal("messages must survive normalization")
	}
}

func TestReplayNormalize_RejectsInvalidEndpoint(t *testing.T) {
	for _, endpoint := range []string{"", "/health", "https://example.com/v1/chat/completions"} {
		if _, _, err := replayNormalize([]byte(`{"model":"m","messages":[]}`), endpoint); err == nil {
			t.Fatalf("unsafe stored endpoint %q must be rejected", endpoint)
		}
	}
	if _, _, err := replayNormalize([]byte(`not json`), "/v1/chat/completions"); err == nil {
		t.Fatal("non-JSON body must be rejected")
	}
}
