package server

import (
    "encoding/json"
    "fmt"
    "net/http"
    "net/http/httptest"
    "strings"
    "sync/atomic"
    "testing"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/adapter"
    "github.com/fusion-gateway/fusion-gateway/internal/cache"
    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/middleware"
    "github.com/fusion-gateway/fusion-gateway/internal/store"
)

func localPinServer(t *testing.T, onCandidate http.HandlerFunc) (*Server, *atomic.Int32, *atomic.Int32) {
    t.Helper()
    s := newTestServer()
    t.Cleanup(s.shutdownCancel)
    s.cache.Close()
    s.cfg.Config.Cache.Enabled = true
    s.cache = cache.New(s.cfg.Config.Cache)
    t.Cleanup(s.cache.Close)
    s.fetchCoalescer = newCoalescer()
    s.router.SetLocalReady(true)
    s.router.SetLocalModels(func() map[string]bool { return map[string]bool{"test-model": true} })
    s.cfg.Config.Backends = map[string]config.BackendConfig{}
    s.cfg.Config.Models.Aliases = map[string]string{"preview": "candidate/test-model"}
    var stable, candidate atomic.Int32
    for _, name := range []string{"fusion-mlx", "candidate"} {
        upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
            var body struct {
                Model string `json:"model"`
                Stream bool `json:"stream"`
                Hint *adapter.KVBranchHint `json:"kv_branch"`
            }
            if json.NewDecoder(r.Body).Decode(&body) != nil || body.Model != "test-model" || r.Header.Get("Authorization") != "Bearer "+name {
                t.Error("Unexpected native model or credential")
            }
            if name == "candidate" {
                candidate.Add(1)
                if onCandidate != nil {
                    onCandidate(w, r)
                    return
                }
            } else {
                stable.Add(1)
                if body.Hint != nil {
                    t.Error("Branch hint reached the default provider")
                }
            }
            if body.Stream {
                w.Header().Set("Content-Type", "text/event-stream")
                fmt.Fprintf(w, "data: {\"id\":\"reply\",\"choices\":[{\"delta\":{\"content\":%q},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", name)
                return
            }
            fmt.Fprintf(w, `{"id":"reply","choices":[{"message":{"role":"assistant","content":%q},"finish_reason":"stop"}]}`, name)
        }))
        t.Cleanup(upstream.Close)
        cfg := config.BackendConfig{BaseURL: upstream.URL, APIKey: name, Type: "fusion-mlx", Enabled: true}
        s.cfg.Config.Backends[name] = cfg
        s.pool.Register(name, adapter.NewFusionMLXProvider(cfg, s.cfg.Config.Routing), cfg)
    }
    return s, &stable, &candidate
}

func pinRequest(model string, stream bool, extra string) *http.Request {
    body := fmt.Sprintf(`{"model":%q,"stream":%t,"prompt":"same","messages":[{"role":"user","content":"same"}]%s}`, model, stream, extra)
    return httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
}

func TestLocalPinDispatchAndRollback(t *testing.T) {
    s, stable, candidate := localPinServer(t, nil)
    for _, tc := range []struct {
        model, want, cacheStatus string
        stream, legacy bool
    }{
        {"test-model", "fusion-mlx", "MISS", false, false},
        {"candidate/test-model", "candidate", "BYPASS", false, false},
        {"preview", "candidate", "BYPASS", false, true},
        {"preview", "candidate", "", true, false},
        {"candidate/test-model", "candidate", "", true, true},
        {"fusion-mlx/test-model", "fusion-mlx", "BYPASS", false, false},
        {"test-model", "fusion-mlx", "HIT", false, false},
    } {
        extra := ""
        if tc.stream && !tc.legacy {
            extra = `,"kv_branch":{"id":"review","version":1}`
        }
        w := httptest.NewRecorder()
        r := pinRequest(tc.model, tc.stream, extra)
        if tc.legacy {
            s.handleCompletions(w, r)
        } else {
            s.handleChatCompletions(w, r)
        }
        if w.Code != 200 || !strings.Contains(w.Body.String(), tc.want) || (tc.stream && !strings.Contains(w.Body.String(), "[DONE]")) || (tc.cacheStatus != "" && w.Header().Get("X-Cache") != tc.cacheStatus) {
            t.Errorf("%+v status=%d cache=%s body=%s", tc, w.Code, w.Header().Get("X-Cache"), w.Body.String())
        }
    }
    if stable.Load() != 2 || candidate.Load() != 4 {
        t.Fatalf("native calls stable=%d candidate=%d", stable.Load(), candidate.Load())
    }
}

func TestLocalPinRejectsBeforeDispatch(t *testing.T) {
    s, stable, candidate := localPinServer(t, nil)
    cfg := s.cfg.Config.Backends["candidate"]
    s.cfg.Config.Backends["missing"] = cfg
    for _, tc := range []struct {
        name string
        status int
    }{{"acl", 403}, {"cache-only", 504}, {"missing", 503}, {"disabled", 503}} {
        r := pinRequest("preview", false, "")
        switch tc.name {
        case "acl":
            key := &config.AuthKeyConfig{AllowedBackends: []string{"local", "fusion-mlx"}}
            r = r.WithContext(middleware.ContextWithPrincipal(r.Context(), &middleware.Principal{KeyConfig:key}))
        case "cache-only":
            r.Header.Set("X-Cache", "only-if-cached")
        case "missing":
            r = pinRequest("missing/test-model", false, "")
        case "disabled":
            cfg.Enabled = false
            s.cfg.Config.Backends["candidate"] = cfg
        }
        w := httptest.NewRecorder()
        s.handleChatCompletions(w, r)
        if w.Code != tc.status || stable.Load()+candidate.Load() != 0 {
            t.Errorf("%s status=%d calls=%d", tc.name, w.Code, stable.Load()+candidate.Load())
        }
    }
}

func TestLocalPinNoDiversion(t *testing.T) {
    for _, stream := range []bool{false, true} {
        var diverted atomic.Int32
        other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
            diverted.Add(1)
            http.Error(w, "unexpected diversion", 500)
        }))
        t.Cleanup(other.Close)
        s, stable, candidate := localPinServer(t, func(w http.ResponseWriter, r *http.Request) {
            http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
        })
        cfg := config.BackendConfig{BaseURL: other.URL, Type: "openai-compatible", Enabled: true}
        s.pool.Register("test-cloud", adapter.NewOpenAICompatibleProvider("test-cloud", cfg), cfg)
        s.cfg.Config.Routing.Fallback.Overflow.Enabled = true
        w := httptest.NewRecorder()
        s.handleChatCompletions(w, pinRequest("preview", stream, ""))
        if w.Code < 400 || candidate.Load() != 1 || stable.Load()+diverted.Load() != 0 {
            t.Errorf("stream=%t status=%d candidate=%d stable=%d diverted=%d", stream, w.Code, candidate.Load(), stable.Load(), diverted.Load())
        }
    }
}

func TestLocalPinFailureIsolation(t *testing.T) {
    s, stable, candidate := localPinServer(t, func(w http.ResponseWriter, r *http.Request) {
        http.Error(w, "unavailable", 503)
    })
    for i := range 20 {
        w := httptest.NewRecorder()
        s.handleChatCompletions(w, pinRequest("preview", i%2 == 0, ""))
        if w.Code < 400 {
            t.Fatal("unexpected candidate success")
        }
    }
    w := httptest.NewRecorder()
    s.handleChatCompletions(w, pinRequest("fusion-mlx/test-model", false, ""))
    if w.Code != 200 || stable.Load() != 1 || candidate.Load() == 0 || candidate.Load() >= 20 {
        t.Fatalf("default status=%d calls=%d candidate calls=%d", w.Code, stable.Load(), candidate.Load())
    }
}

func TestLocalPinBusy(t *testing.T) {
    s, stable, candidate := localPinServer(t, nil)
    cfg := s.cfg.Config.Backends["candidate"]
    routing := s.cfg.Config.Routing
    routing.LocalPriority.MaxConcurrent = 1
    engine := adapter.NewFusionMLXProvider(cfg, routing)
    s.pool.Register("candidate", engine, cfg)
    release, ok := engine.AcquireLocalSlot()
    if !ok {
        t.Fatal("unable to reserve candidate slot")
    }
    defer release()
    s.taskRegistry = NewTaskRegistry()
    for i, stream := range []bool{false, true, true, true} {
        r := pinRequest("preview", stream, "")
        if i == 2 {
            s.streamBuffers = NewStreamBufferStore(32, 1<<20, 0, time.Minute)
        }
        if i == 3 {
            r = r.WithContext(middleware.InjectRequestID(r.Context(), "busy"))
        }
        w := httptest.NewRecorder()
        s.handleChatCompletions(w, r)
        if w.Code != 503 || !strings.Contains(w.Body.String(), "local_slot_full") || stable.Load()+candidate.Load() != 0 {
            t.Errorf("busy case %d: status=%d body=%s", i, w.Code, w.Body.String())
        }
    }
}

func TestLocalPinFreshDuringCooldown(t *testing.T) {
    s, stable, candidate := localPinServer(t, nil)
    s.cfg.Config.Routing.Fallback.Overflow.Enabled = true
    s.cfg.Config.Routing.Fallback.Overflow.Cooldown = time.Minute
    s.overflow.armCooldown(time.Now(), time.Minute)
    s.semanticCache = cache.NewSemanticCache(config.SemanticCacheConfig{
        Enabled: true, SimilarityThreshold: 0.95, MaxEntries: 10,
    }, func(string) ([]float64, error) {
        t.Error("pinned prompt reached semantic cache")
        return []float64{1, 0}, nil
    })
    t.Cleanup(s.semanticCache.Close)
    s.streamBuffers = NewStreamBufferStore(32, 1<<20, 0, time.Minute)
    s.taskRegistry = NewTaskRegistry()
    for _, stream := range []bool{false, true} {
        entry := &store.RequestLog{}
        r := middleware.WithRequestLogContext(pinRequest("preview", stream, ""), entry)
        r = r.WithContext(middleware.InjectRequestID(r.Context(), "cooldown"))
        w := httptest.NewRecorder()
        s.handleChatCompletions(w, r)
        if w.Code != 200 || entry.ChannelName != "candidate" || !strings.Contains(w.Body.String(), "candidate") {
            t.Errorf("stream=%t status=%d channel=%s", stream, w.Code, entry.ChannelName)
        }
    }
    if stable.Load() != 0 || candidate.Load() != 2 {
        t.Fatalf("native calls stable=%d candidate=%d", stable.Load(), candidate.Load())
    }
}

func TestLocalPinConcurrentSamePrompt(t *testing.T) {
    started, release := make(chan struct{}), make(chan struct{})
    s, stable, candidate := localPinServer(t, func(w http.ResponseWriter, r *http.Request) {
        close(started)
        <-release
        fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"candidate"}}]}`)
    })
    done := make(chan *httptest.ResponseRecorder, 2)
    send := func(model string) {
        w := httptest.NewRecorder()
        s.handleChatCompletions(w, pinRequest(model, false, ""))
        done <- w
    }
    go send("preview")
    select {
    case <-started:
    case <-done:
        t.Fatal("candidate did not reach the named provider")
    case <-time.After(3*time.Second):
        close(release)
        t.Fatal("candidate startup timed out")
    }
    go send("test-model")
    select {
    case w := <-done:
        close(release)
        if w.Code != 200 || !strings.Contains(w.Body.String(), "fusion-mlx") {
            t.Error("default request did not complete independently")
        }
    case <-time.After(3*time.Second):
        close(release)
        t.Error("default request blocked on a candidate fetch")
    }
    if w := <-done; w.Code != 200 || !strings.Contains(w.Body.String(), "candidate") || candidate.Load() != 1 || stable.Load() != 1 {
        t.Error("concurrent requests did not stay isolated")
    }
}

func TestQualifiedLocalPinRejectedOnNonChatSurfaces(t *testing.T) {
    s, _, _ := localPinServer(t, nil)
    cases := []struct {
        name, path, body string
        handler          func(http.ResponseWriter, *http.Request)
    }{
        {"messages", "/v1/messages", `{"model":"candidate/test-model","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, s.handleAnthropicMessages},
        {"embeddings", "/v1/embeddings", `{"model":"candidate/test-model","input":"hi"}`, s.handleEmbeddings},
        {"rerank", "/v1/rerank", `{"model":"candidate/test-model","query":"q","documents":["a"]}`, s.handleRerank},
    }
    for _, tc := range cases {
        w := httptest.NewRecorder()
        tc.handler(w, httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body)))
        if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "unsupported_local_pin") {
            t.Errorf("%s: status=%d body=%s, want 400 unsupported_local_pin", tc.name, w.Code, w.Body.String())
        }
    }
}

func TestQualifiedFusionMLXPinAllowedOnNonChatSurfaces(t *testing.T) {
    s, _, _ := localPinServer(t, nil)
    // The canonical fusion-mlx pin and bare models must keep working on
    // embeddings — only foreign native pins are rejected.
    w := httptest.NewRecorder()
    s.handleEmbeddings(w, httptest.NewRequest(http.MethodPost, "/v1/embeddings", strings.NewReader(`{"model":"fusion-mlx/test-model","input":"hi"}`)))
    if w.Code != 200 {
        t.Fatalf("fusion-mlx pin on embeddings: status=%d body=%s", w.Code, w.Body.String())
    }
}

func TestLocalPinOnlyIfCachedRejectionHasNoBypassHeader(t *testing.T) {
    s, _, _ := localPinServer(t, nil)
    w := httptest.NewRecorder()
    r := pinRequest("candidate/test-model", false, "")
    r.Header.Set("X-Cache", "only-if-cached")
    s.handleChatCompletions(w, r)
    if w.Code != http.StatusGatewayTimeout {
        t.Fatalf("status = %d, want 504", w.Code)
    }
    if got := w.Header().Get("X-Cache"); got == "BYPASS" {
        t.Fatalf("504 rejection must not carry X-Cache: BYPASS")
    }
}
