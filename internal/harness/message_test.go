package harness

import (
    "encoding/json"
    "strings"
    "testing"
)

func TestMessageContentPreservesStructuredPayload(t *testing.T) {
    message := Message{Role: "user", Content: []any{map[string]any{"type": "text", "text": "hello"}, map[string]any{"type": "image_url", "image_url": map[string]any{"url": "https://example.invalid/image.png"}}}}
    encoded, err := json.Marshal(message)
    if err != nil {
        t.Fatal(err)
    }
    if !strings.Contains(string(encoded), `"image_url"`) || !strings.Contains(string(encoded), `"type":"text"`) {
        t.Fatalf("structured content flattened or lost: %s", encoded)
    }
}
