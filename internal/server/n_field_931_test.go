package server

import (
    "testing"

    "github.com/fusion-gateway/fusion-gateway/internal/adapter"
)

// Issue #931: `n` is an OpenAI-semantic field and must not be rejected by
// the cluster master chat contract (#868) — it is now forwarded, not dropped.
func TestUnsupportedChatFieldsAcceptsN(t *testing.T) {
    unknown := unsupportedChatFields([]byte(`{"model":"m","messages":[],"n":4}`))
    if len(unknown) != 0 {
        t.Fatalf("expected no unknown fields for n, got %v", unknown)
    }
}

func TestMultiChoiceRequested(t *testing.T) {
    n4 := 4
    n1 := 1
    zero := 0
    cases := []struct {
        name string
        req  *adapter.ChatRequest
        want bool
    }{
        {"nil", &adapter.ChatRequest{}, false},
        {"one", &adapter.ChatRequest{N: &n1}, false},
        {"zero", &adapter.ChatRequest{N: &zero}, false},
        {"four", &adapter.ChatRequest{N: &n4}, true},
    }
    for _, tc := range cases {
        if got := multiChoiceRequested(tc.req); got != tc.want {
            t.Fatalf("%s: multiChoiceRequested = %v, want %v", tc.name, got, tc.want)
        }
    }
}
