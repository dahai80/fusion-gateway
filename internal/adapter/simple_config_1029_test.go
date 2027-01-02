package adapter

import (
    "context"
    "encoding/json"
    "net/http"
    "net/http/httptest"
    "strings"
    "testing"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
)

// #1029: the minimal sample (config.simple.yaml) and the Console bundle
// must specify provider types that the registry actually knows, and
// enablement must be explicit. These tests exercise provider construction,
// not just config parsing.

func Test1029_SimpleSampleProvidersConstruct(t *testing.T) {
    snap, err := config.Load("../../config.simple.yaml")
    if err != nil {
        t.Fatalf("load config.simple.yaml: %v", err)
    }
    bc, ok := snap.Config.Backends["fusion-mlx"]
    if !ok {
        t.Fatal("fusion-mlx backend missing from sample")
    }
    if bc.Type != "fusion-mlx" {
        t.Fatalf("sample local backend type = %q, want fusion-mlx (registered provider type)", bc.Type)
    }
    if !bc.Enabled {
        t.Fatal("sample local backend must be explicitly enabled")
    }
    pool := NewPool()
    if err := pool.BuildProviders(snap); err != nil {
        t.Fatalf("provider construction from sample failed: %v", err)
    }
    p, ok := pool.SnapshotProviders()["fusion-mlx"]
    if !ok {
        t.Fatal("fusion-mlx provider was not registered from sample")
    }
    if _, isMlx := p.(*FusionMLXProvider); !isMlx {
        t.Fatalf("registered provider type %T, want *FusionMLXProvider", p)
    }
}

func Test1029_UnsupportedEnabledTypeFailsValidation(t *testing.T) {
    snap, err := config.Load("../../config.simple.yaml")
    if err != nil {
        t.Fatalf("load config.simple.yaml: %v", err)
    }
    bad := snap.Config.Backends["fusion-mlx"]
    bad.Type = "openai"
    bad.Enabled = true
    snap.Config.Backends["fusion-mlx"] = bad
    pool := NewPool()
    err = pool.BuildProviders(snap)
    if err == nil {
        t.Fatal("enabled backend with unregistered type must fail construction")
    }
    if !strings.Contains(err.Error(), "unknown backend type") {
        t.Fatalf("error %q does not identify the unknown type", err)
    }
}

func Test1029_SampleLocalBackendServesAuthenticatedQualifiedStream(t *testing.T) {
    var gotAuth string
    var gotModel string
    srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        switch r.URL.Path {
        case "/v1/models":
            w.WriteHeader(http.StatusOK)
        case "/v1/chat/completions":
            gotAuth = r.Header.Get("Authorization")
            var req struct {
                Model string `json:"model"`
            }
            body := make([]byte, 4096)
            n, _ := r.Body.Read(body)
            _ = json.Unmarshal(body[:n], &req)
            gotModel = req.Model
            w.WriteHeader(http.StatusOK)
            _, _ = w.Write([]byte("data: {\"id\":\"s1\",\"object\":\"chat.completion.chunk\",\"model\":\"qwen3\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"}}]}\n\n" +
                "data: [DONE]\n\n"))
        default:
            w.WriteHeader(http.StatusNotFound)
        }
    }))
    defer srv.Close()

    snap, err := config.Load("../../config.simple.yaml")
    if err != nil {
        t.Fatalf("load config.simple.yaml: %v", err)
    }
    bc := snap.Config.Backends["fusion-mlx"]
    bc.BaseURL = srv.URL
    bc.APIKey = "test-engine-key"
    factory, err := LookupProviderFactory(bc.Type)
    if err != nil {
        t.Fatalf("factory lookup: %v", err)
    }
    p := factory("fusion-mlx", bc, snap)

    ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
    defer cancel()
    ch, err := p.StreamChat(ctx, &ChatRequest{
        Model:    "fusion-mlx/qwen3",
        Messages: []ChatMessage{{Role: "user", Content: "hi"}},
    })
    if err != nil {
        t.Fatalf("stream chat: %v", err)
    }
    sawDelta := false
    sawDone := false
    for chunk := range ch {
        for _, c := range chunk.Choices {
            if delta, ok := c.Delta.(map[string]interface{}); ok {
                if content, ok := delta["content"].(string); ok && content != "" {
                    sawDelta = true
                }
            }
        }
        if string(chunk.Raw) == "[DONE]" {
            sawDone = true
        }
    }
    if gotAuth != "Bearer test-engine-key" {
        t.Fatalf("engine did not receive authenticated request, Authorization=%q", gotAuth)
    }
    if gotModel == "" {
        t.Fatal("engine received no model field")
    }
    if !sawDelta || !sawDone {
        t.Fatalf("stream incomplete: delta=%v done=%v", sawDelta, sawDone)
    }
}
