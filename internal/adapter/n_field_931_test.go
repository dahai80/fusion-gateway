package adapter

import (
    "encoding/json"
    "strings"
    "testing"
)

// Issue #931: the gateway silently dropped the OpenAI `n` (multi-choice)
// field when proxying, because ChatRequest had no N field and the upstream
// body was rebuilt via json.Marshal(req). fusion-mlx honors n (fan-out
// dispatch); GRPO trainers depending on n>1 received 1 choice instead of N.
func TestChatRequestMarshalsNField(t *testing.T) {
    n := 4
    body, err := json.Marshal(&ChatRequest{Model: "m", N: &n})
    if err != nil {
        t.Fatal(err)
    }
    if !strings.Contains(string(body), `"n":4`) {
        t.Fatalf("expected n:4 in marshaled body, got %s", body)
    }
}

func TestChatRequestOmitsNFieldWhenNil(t *testing.T) {
    body, err := json.Marshal(&ChatRequest{Model: "m"})
    if err != nil {
        t.Fatal(err)
    }
    if strings.Contains(string(body), `"n"`) {
        t.Fatalf("expected n omitted when nil, got %s", body)
    }
}
