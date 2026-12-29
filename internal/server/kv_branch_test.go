package server

import (
    "encoding/json"
    "fmt"
    "net/http"
    "net/http/httptest"
    "strings"
    "sync/atomic"
    "testing"

    "github.com/fusion-gateway/fusion-gateway/internal/adapter"
    "github.com/fusion-gateway/fusion-gateway/internal/cache"
    "github.com/fusion-gateway/fusion-gateway/internal/config"
)

func TestBranchInvalidNeverDispatches(t *testing.T) {
    provider, s := bypassTestProvider()
    defer s.cache.Close()
    defer s.shutdownCancel()
    for _, hint := range []string{
        `true`, `{}`, `{"id":" ","version":1}`, `{"id":"a"}`,
        `{"id":"a","version":-1}`, `{"id":"a","version":9223372036854775808}`,
        `{"id":"a","version":null}`, `{"id":"a","version":1.0}`, `{"id":"a","version":true}`,
        `{"id":"a","version":1,"end":null}`, `{"id":"a","version":1,"end":"false"}`,
        `{"id":"a","version":1,"End":true}`, `{"id":"a","version":1,"extra":false}`,
        `{"id":"` + strings.Repeat("x", 129) + `","version":1}`,
    } {
        for _, stream := range []bool{false, true} {
            body := fmt.Sprintf(`{"model":"qwen2.5-7b","messages":[{"role":"user","content":"hi"}],"stream":%t,"kv_branch":%s}`, stream, hint)
            rec := runBypassChat(s, body, false)
            if rec.Code != 400 || provider.calls.Load() != 0 {
                t.Fatalf("invalid hint: got %d, provider calls %d", rec.Code, provider.calls.Load())
            }
        }
    }
}

func TestBranchOnlyIfCachedNeverExecutes(t *testing.T) {
    provider, s := bypassTestProvider()
    defer s.cache.Close()
    body := `{"model":"qwen2.5-7b","messages":[{"role":"user","content":"hi"}],"kv_branch":{"id":"review","version":1}}`
    r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
    r.Header.Set("X-Cache", "only-if-cached")
    rec := httptest.NewRecorder()
    s.handleChatCompletions(rec, r)
    if rec.Code != 504 || provider.calls.Load() != 0 || !strings.Contains(rec.Body.String(), "kv_branch_uncacheable") {
        t.Fatalf("expected cache-only refusal, got %d and %d calls", rec.Code, provider.calls.Load())
    }
}

func TestBranchBypassesSemanticCache(t *testing.T) {
    var embeddings atomic.Int32
    s, _ := newSemanticTestServer(t, func(prompt string) ([]float64, error) {
        embeddings.Add(1)
        return testEmbedFn(prompt)
    })
    defer s.shutdownCancel()
    s.router.SetLocalReady(true)
    const base = `{"model":"test-model","messages":[{"role":"user","content":"hello semantic world"}]`
    rec := runBypassChat(s, base+`,"kv_branch":{"id":"b","version":1}}`, false)
    if rec.Code != 200 || embeddings.Load() != 0 {
        t.Fatalf("hinted response %d, embeddings %d", rec.Code, embeddings.Load())
    }
    rec = runBypassChat(s, base+`}`, false)
    if rec.Code != 200 || embeddings.Load() == 0 || rec.Header().Get("X-Semantic-Cache") == "HIT" {
        t.Fatal("ordinary request must exercise semantic lookup without a hinted hit")
    }
}

func TestBranchNotSentToGenericProvider(t *testing.T) {
    var calls atomic.Int32
    upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        calls.Add(1)
        var body map[string]json.RawMessage
        if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["kv_branch"] != nil || body["LocalKVBranch"] != nil {
            t.Error("generic upstream received malformed body or local metadata")
        }
        if string(body["stream"]) == "true" {
            fmt.Fprint(w, "data: [DONE]\n\n")
            return
        }
        fmt.Fprint(w, `{"id":"generic"}`)
    }))
    defer upstream.Close()
    p := adapter.NewOpenAICompatibleProvider("test-cloud", config.BackendConfig{BaseURL: upstream.URL})
    hint := adapter.KVBranchHint{ID: "private", Version: 1}
    req := &adapter.ChatRequest{Model: "test-model", LocalKVBranch: &hint}
    if _, err := p.Chat(t.Context(), req); err != nil {
        t.Fatal(err)
    }
    req.Stream = true
    ch, err := p.StreamChat(t.Context(), req)
    if err != nil {
        t.Fatal(err)
    }
    for range ch {
    }
    if calls.Load() != 2 {
        t.Fatal("expected both ordinary and streaming requests")
    }
}

func TestLocalBranchLifecycle(t *testing.T) {
    const create = `{"id":"review","version":9007199254740993}`
    const end = `{"id":"review","version":9007199254740994,"end":true}`
    var calls atomic.Int32
    upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        var body struct {
            Branch json.RawMessage `json:"kv_branch"`
            Stream bool `json:"stream"`
        }
        if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
            t.Error(err)
            return
        }
        i := calls.Add(1)
        want := []string{"", create, end, create}
        if i > int32(len(want)) || string(body.Branch) != want[i-1] {
            t.Errorf("upstream request %d: unexpected kv_branch %q", i, body.Branch)
        }
        if body.Stream {
            w.Header().Set("Content-Type", "text/event-stream")
            fmt.Fprint(w, "data: {\"id\":\"reply\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n")
            return
        }
        fmt.Fprintf(w, `{"id":"reply-%d","choices":[{"index":0,"message":{"role":"assistant","content":"ok"}}]}`, i)
    }))
    defer upstream.Close()
    s := newTestServer()
    defer s.shutdownCancel()
    s.router.SetLocalReady(true)
    cfg := config.BackendConfig{BaseURL: upstream.URL, Type: "fusion-mlx", Enabled: true}
    s.pool.Register("fusion-mlx", adapter.NewFusionMLXProvider(cfg, s.cfg.Config.Routing), cfg)
    s.cache.Close()
    s.cfg.Config.Cache.Enabled = true
    s.cache = cache.New(s.cfg.Config.Cache)
    defer s.cache.Close()
    for i, hint := range []string{"", create, end, create, ""} {
        extra := ""
        if hint != "" {
            extra = `,"kv_branch":` + hint
        }
        body := fmt.Sprintf(`{"model":"test-model","messages":[{"role":"user","content":"hi"}],"stream":%t%s}`, i == 3, extra)
        rec := httptest.NewRecorder()
        s.handleChatCompletions(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body)))
        if rec.Code != 200 {
            t.Fatalf("step %d: %d %s", i, rec.Code, rec.Body.String())
        }
        if hint != "" && rec.Header().Get("X-Cache") != "BYPASS" {
            t.Errorf("step %d: expected bypass, got %q", i, rec.Header().Get("X-Cache"))
        }
        if i == 4 && (rec.Header().Get("X-Cache") != "HIT" || !strings.Contains(rec.Body.String(), "reply-1")) {
            t.Error("ordinary cache entry not preserved")
        }
    }
    if calls.Load() != 4 {
        t.Fatalf("expected four upstream requests, got %d", calls.Load())
    }
}
