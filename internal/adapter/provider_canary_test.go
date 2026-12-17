package adapter

import (
    "context"
    "net/http"
    "testing"
)

func Test843_InjectFusionHeadersStableControlCarriesRevisionWithoutMountingAdapter(t *testing.T) {
    ctx := WithCanarySelection(context.Background(), "lora-nightly", "stable")
    req, _ := http.NewRequest("POST", "http://localhost:11434/v1/chat/completions", nil)
    InjectFusionHeaders(ctx, req)
    if got := req.Header.Get("X-Fusion-Adapter-Id"); got != "lora-nightly" {
        t.Fatalf("stable control lost canary revision attribution: %q", got)
    }
    if got := req.Header.Get("X-Fusion-Canary-Group"); got != "stable" {
        t.Fatalf("stable control group = %q", got)
    }
}

func TestInjectFusionHeadersCanarySelection(t *testing.T) {
    ctx := WithCanarySelection(context.Background(), "qwen-lora-nightly-7", "sampled")
    req, _ := http.NewRequest("POST", "http://localhost:11434/v1/chat/completions", nil)
    InjectFusionHeaders(ctx, req)
    if got := req.Header.Get("X-Fusion-Adapter-Id"); got != "qwen-lora-nightly-7" {
        t.Fatalf("X-Fusion-Adapter-Id = %q, want %q", got, "qwen-lora-nightly-7")
    }
    if got := req.Header.Get("X-Fusion-Canary-Group"); got != "sampled" {
        t.Fatalf("X-Fusion-Canary-Group = %q, want %q", got, "sampled")
    }
}

func TestInjectFusionHeadersCanaryOmittedWithoutSelection(t *testing.T) {
    req, _ := http.NewRequest("POST", "http://localhost:11434/v1/chat/completions", nil)
    InjectFusionHeaders(context.Background(), req)
    if got := req.Header.Get("X-Fusion-Adapter-Id"); got != "" {
        t.Fatalf("X-Fusion-Adapter-Id = %q, want empty", got)
    }
    if got := req.Header.Get("X-Fusion-Canary-Group"); got != "" {
        t.Fatalf("X-Fusion-Canary-Group = %q, want empty", got)
    }
}

func TestInjectFusionHeadersCanaryEmptyAdapterOmits(t *testing.T) {
    ctx := WithCanarySelection(context.Background(), "", "none")
    req, _ := http.NewRequest("POST", "http://localhost:11434/v1/chat/completions", nil)
    InjectFusionHeaders(ctx, req)
    if got := req.Header.Get("X-Fusion-Adapter-Id"); got != "" {
        t.Fatalf("X-Fusion-Adapter-Id = %q, want empty for empty adapter", got)
    }
}
