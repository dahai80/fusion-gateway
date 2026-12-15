package server

import (
    "context"
    "encoding/json"
    "fmt"
    "io"
    "net/http"
    "net/http/httptest"
    "strings"
    "testing"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/adapter"
    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/middleware"
    "github.com/fusion-gateway/fusion-gateway/internal/router"
    "github.com/fusion-gateway/fusion-gateway/internal/tokenizer"
)

const data844 = `{"id":"c844","model":"test-model","choices":[{"index":0,"delta":{"content":"OK"}}]}`
const finish844 = `{"id":"c844","model":"test-model","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`
const usage844 = `{"id":"c844","object":"chat.completion.chunk","model":"test-model","choices":[],"usage":{"prompt_tokens":30,"completion_tokens":3,"total_tokens":33,"prompt_tokens_details":{"cached_tokens":8},"completion_tokens_details":{"reasoning_tokens":1},"provenance":"final"}}`
const done844 = "[DONE]"

type disconnectedWriter844 struct{ *httptest.ResponseRecorder }

func (w disconnectedWriter844) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

type streamCase844 struct {
    enabled, includeUsage, resume, disconnect, ticker, cloud, watchdog, localCompatible, typedNonlocal, unclassifiedMLX bool
}

func runStream844(t *testing.T, tc streamCase844, frames ...string) (body string, upstreamUsage bool) {
    t.Helper()
    requestUsage := make(chan bool, 1)
    upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        var req adapter.ChatRequest
        if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
            http.Error(w, "bad request", http.StatusBadRequest)
            return
        }
        requestUsage <- req.StreamOptions != nil && req.StreamOptions.IncludeUsage
        w.Header().Set("Content-Type", "text/event-stream")
        for _, f := range frames {
            fmt.Fprintf(w, "data: %s\n\n", f)
        }
        if tc.watchdog {
            w.(http.Flusher).Flush()
            <-r.Context().Done()
        }
    }))
    t.Cleanup(upstream.Close)

    s := newTestServerR2()
    t.Cleanup(s.cache.Close)
    s.cfg.Config.Routing.Stream.TerminatorUsage = &tc.enabled
    if tc.ticker {
        s.cfg.Config.Routing.Stream.KeepaliveInterval = time.Minute
    }
    if tc.watchdog {
        s.cfg.Config.Routing.Stream.KeepaliveInterval = 10*time.Millisecond
        s.cfg.Config.Routing.Stream.IdleTimeout = 100*time.Millisecond
    }
    const sid = "stream-844"
    if tc.resume {
        s.streamBuffers = NewStreamBufferStore(32, 1<<20, 0, time.Minute)
    }
    upstreamConfig := config.BackendConfig{BaseURL: upstream.URL}
    var provider adapter.Provider = adapter.NewFusionMLXProvider(upstreamConfig, config.RoutingConfig{})
    decision := &router.RouteDecision{Backend: router.LocalBackend}
    if tc.localCompatible {
        mlx := provider.(*adapter.FusionMLXProvider)
        provider = adapter.WrapLocalSlot(adapter.NewOpenAICompatibleProvider("fusion-mlx", upstreamConfig), mlx)
    }
    if tc.cloud {
        provider = adapter.NewOpenAICompatibleProvider("test-cloud", upstreamConfig)
    }
    if tc.unclassifiedMLX {
        provider = adapter.NewOpenAICompatibleProvider("fusion-mlx", upstreamConfig)
    }
    if tc.cloud || tc.typedNonlocal {
        decision.Backend = router.CloudBackend
    }
    req := &adapter.ChatRequest{Model: "test-model", Stream: true, StreamOptions: &adapter.StreamOptions{IncludeUsage: tc.includeUsage}}
    ctx := middleware.InjectRequestID(context.Background(), sid)
    rec := httptest.NewRecorder()
    var w http.ResponseWriter = rec
    if tc.disconnect {
        w = disconnectedWriter844{rec}
    }
    s.handleStreamChat(ctx, w, provider, req, decision, tokenizer.TokenBudget{InputTokens: 10}, time.Now())
    select {
    case upstreamUsage = <-requestUsage:
    default:
        t.Fatal("gateway did not stream the upstream request")
    }
    if req.StreamOptions.IncludeUsage != tc.includeUsage {
        t.Fatal("upstream option mutated the downstream request")
    }
    if !tc.disconnect {
        return rec.Body.String(), upstreamUsage
    }
    buf := s.streamBuffers.Get(sid)
    if buf == nil || !buf.IsFinalized() {
        t.Fatal("replay buffer was not finalized")
    }
    var replay strings.Builder
    for _, f := range buf.FramesAfter(0) {
        replay.Write(f.frame)
    }
    return replay.String(), upstreamUsage
}

func assertStream844(t *testing.T, body, wantUsage string) {
    t.Helper()
    var found []string
    var terminal []string
    for _, line := range strings.Split(body, "\n") {
        data, ok := strings.CutPrefix(line, "data: ")
        if !ok {
            continue
        }
        terminal = append(terminal, data)
        if data == done844 {
            continue
        }
        var frame struct{ Usage *json.RawMessage }
        if err := json.Unmarshal([]byte(data), &frame); err != nil {
            t.Fatalf("bad SSE frame: %q", data)
        }
        if frame.Usage != nil {
            found = append(found, data)
        }
    }
    if len(terminal) == 0 || terminal[len(terminal)-1] != done844 || strings.Count(body, "data: [DONE]\n") != 1 {
        t.Fatalf("expected one trailing [DONE], got %s", body)
    }
    if wantUsage == "" {
        if len(found) != 0 {
            t.Fatalf("unexpected usage frames: %v", found)
        }
        return
    }
    if len(found) != 1 || found[0] != wantUsage || terminal[len(terminal)-2] != wantUsage {
        t.Fatalf("expected exactly one unchanged upstream usage frame before [DONE], got %s", body)
    }
}

func Test844_TerminatorAuthoritative(t *testing.T) {
    for _, ticker := range []bool{false, true} {
        inlineUsage := strings.TrimSuffix(data844, "}") + `,"usage":{"prompt_tokens":30,"completion_tokens":1,"total_tokens":31}}`
        body, requested := runStream844(t, streamCase844{enabled: true, ticker: ticker}, inlineUsage, usage844, finish844, usage844, done844)
        assertStream844(t, body, usage844)
        if !requested {
            t.Error("gateway must request usage from MLX independently of downstream")
        }
    }
}

func Test844_TerminatorMLXFinalInline(t *testing.T) {
    const finalUsage = `{"prompt_tokens":30,"completion_tokens":3,"total_tokens":33,"prompt_tokens_details":{"cached_tokens":0},"generation_duration":7.04,"provenance":"final"}`
    const final = `{"id":"c844","object":"chat.completion.chunk","model":"test-model","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":` + finalUsage + `}`
    const want = `{"choices":[],"id":"c844","model":"test-model","object":"chat.completion.chunk","usage":` + finalUsage + `}`
    const standard = `{"id":"c844","choices":[],"usage":{"total_tokens":33,"completion_tokens":3,"prompt_tokens_details":{"cached_tokens":0},"prompt_tokens":30}}`
    for _, tc := range []struct {
        name string
        settings streamCase844
        frames []string
        usage string
    }{
        {"local", streamCase844{enabled: true}, []string{data844, final, done844}, want},
        {"configured", streamCase844{includeUsage: true, localCompatible: true, ticker: true}, []string{data844, final, done844}, want},
        {"resume", streamCase844{enabled: true, resume: true, disconnect: true}, []string{data844, final, done844}, want},
        {"cloud", streamCase844{includeUsage: true, cloud: true}, []string{data844, final, done844}, ""},
        {"typed_nonlocal", streamCase844{includeUsage: true, typedNonlocal: true}, []string{data844, final, done844}, ""},
        {"unclassified_mlx_name", streamCase844{includeUsage: true, unclassifiedMLX: true}, []string{data844, final, done844}, ""},
        {"matching_standard", streamCase844{enabled: true}, []string{data844, final, standard, done844}, standard},
        {"matching_standard_resume", streamCase844{enabled: true, resume: true, disconnect: true}, []string{data844, final, standard, done844}, standard},
        {"conflicting_standard", streamCase844{enabled: true}, []string{data844, final, strings.Replace(standard, `"cached_tokens":0`, `"cached_tokens":1`, 1), done844}, ""},
        {"provisional", streamCase844{enabled: true}, []string{data844, strings.Replace(final, `"final"`, `"partial"`, 1), done844}, ""},
        {"missing_done", streamCase844{enabled: true}, []string{data844, final}, ""},
        {"duplicate_counters", streamCase844{enabled: true}, []string{data844, strings.Replace(final, `"total_tokens":33`, `"total_tokens":33,"total_tokens":33`, 1), done844}, ""},
    } {
        t.Run(tc.name, func(t *testing.T) {
            body, _ := runStream844(t, tc.settings, tc.frames...)
            assertStream844(t, body, tc.usage)
            var frames []string
            for _, line := range strings.Split(body, "\n") {
                if data, ok := strings.CutPrefix(line, "data: "); ok {
                    frames = append(frames, data)
                }
            }
            wantCount := 3
            if tc.usage != "" {
                wantCount++
            }
            if len(frames) != wantCount || !strings.Contains(frames[0], `"content":"OK"`) || !strings.Contains(frames[1], `"finish_reason":"stop"`) {
                t.Fatalf("expected content, finish, optional usage, and DONE in order: %s", body)
            }
        })
    }
}

func Test844_TerminatorIncomplete(t *testing.T) {
    for _, tc := range []struct {
        name string
        frames []string
    }{
        {"missing", []string{data844, finish844, done844}},
        {"bare_eof", []string{data844, finish844, usage844}},
        {"no_finish", []string{data844, usage844, done844}},
        {"conflicting", []string{data844, finish844, usage844, strings.Replace(strings.Replace(usage844, `"prompt_tokens":30`, `"prompt_tokens":31`, 1), `"total_tokens":33`, `"total_tokens":34`, 1), done844}},
        {"incomplete_fields", []string{data844, finish844, strings.Replace(strings.Replace(usage844, `"completion_tokens":3,`, "", 1), `"total_tokens":33`, `"total_tokens":30`, 1), done844}},
        {"malformed_after_candidate", []string{data844, finish844, usage844, strings.Replace(usage844, `"completion_tokens":3`, `"completion_tokens":"unknown"`, 1), done844}},
        {"duplicate_usage", []string{data844, finish844, `{"choices":[],"usage":{"prompt_tokens":30,"completion_tokens":3},"usage":{"total_tokens":33}}`, done844}},
        {"invalid_reasoning", []string{data844, finish844, strings.Replace(usage844, `"reasoning_tokens":1`, `"reasoning_tokens":4`, 1), done844}},
    } {
        t.Run(tc.name, func(t *testing.T) {
            body, _ := runStream844(t, streamCase844{enabled: true, includeUsage: true}, tc.frames...)
            assertStream844(t, body, "")
            body, _ = runStream844(t, streamCase844{enabled: true, resume: true}, tc.frames...)
            assertStream844(t, body, "")
        })
    }
}

func Test844_TerminatorWatchdog(t *testing.T) {
    for _, resume := range []bool{false, true} {
        body, _ := runStream844(t, streamCase844{enabled: true, resume: resume, watchdog: true}, data844, finish844, usage844)
        assertStream844(t, body, "")
    }
}

func Test844_TerminatorKillSwitch(t *testing.T) {
    body, requested := runStream844(t, streamCase844{}, data844, finish844, usage844, done844)
    assertStream844(t, body, "")
    if requested {
        t.Error("feature disabled and caller opted out, but usage was forced upstream")
    }
    body, requested = runStream844(t, streamCase844{includeUsage: true}, data844, finish844, usage844, done844)
    assertStream844(t, body, usage844)
    if !requested {
        t.Error("caller opted in but usage was not requested upstream")
    }
}

func Test844_TerminatorForwardsUpstreamError(t *testing.T) {
    frame := `{"choices":[],"error":{"type":"upstream_failure","message":"generation failed"},"usage":{"prompt_tokens":30,"completion_tokens":3,"total_tokens":33}}`
    body, _ := runStream844(t, streamCase844{enabled: true}, data844, frame, done844)
    assertStream844(t, body, "")
    if !strings.Contains(body, `"type":"upstream_failure"`) {
        t.Fatal("gateway hid upstream stream error")
    }
}

func Test844_TerminatorConfiguredMLX(t *testing.T) {
    body, requested := runStream844(t, streamCase844{enabled: true, localCompatible: true}, data844, finish844, usage844, done844)
    if !requested {
        t.Error("configured OpenAI-compatible MLX did not receive include_usage")
    }
    assertStream844(t, body, usage844)
}

func Test844_TerminatorUnverifiedProvider(t *testing.T) {
    body, requested := runStream844(t, streamCase844{enabled: true, cloud: true}, data844, finish844, usage844, done844)
    if requested {
        t.Error("gateway forced stream_options on an unverified provider")
    }
    assertStream844(t, body, usage844)
}

func Test844_TerminatorReplayAfterDisconnect(t *testing.T) {
    for _, ticker := range []bool{false, true} {
        for _, disconnect := range []bool{false, true} {
            tc := streamCase844{enabled: true, resume: true, disconnect: disconnect, ticker: ticker}
            body, requested := runStream844(t, tc, data844, usage844, finish844, usage844, done844)
            assertStream844(t, body, usage844)
            if !requested {
                t.Error("resumable gateway stream did not request upstream usage")
            }
        }
    }
}
