package server

import (
    "context"
    "encoding/json"
    "net/http"
    "net/http/httptest"
    "os"
    "reflect"
    "strings"
    "testing"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/adapter"
    "github.com/fusion-gateway/fusion-gateway/internal/budgetjournal"
    "github.com/fusion-gateway/fusion-gateway/internal/cache"
    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/cost"
    "github.com/fusion-gateway/fusion-gateway/internal/harness"
    "github.com/fusion-gateway/fusion-gateway/internal/middleware"
    "github.com/fusion-gateway/fusion-gateway/internal/router"
    "github.com/fusion-gateway/fusion-gateway/internal/taskidentity"
)

type fp002Provider struct {
    mockProvider
    calls int
}

func (p *fp002Provider) Chat(_ context.Context, _ *adapter.ChatRequest) (*adapter.ChatResponse, error) {
    p.calls++
    return &adapter.ChatResponse{Model: "m", Choices: []adapter.ChatChoice{{Message: adapter.ChatMessage{Role: "assistant", Content: "ok"}}}, Usage: adapter.UsageResponse{PromptTokens: 7, CompletionTokens: 3, TotalTokens: 10}}, nil
}

func TestFP002TaskDeclarationAtHTTPBoundary(t *testing.T) {
    s := newTestServer()
    s.taskRegistry = NewTaskRegistry()
    provider := &fp002Provider{mockProvider: mockProvider{name: "fusion-mlx", healthy: true}}
    s.pool.Register("fusion-mlx", provider, config.BackendConfig{Enabled: true, Type: "fusion-mlx"})
    s.cfg.Config.Routing.Mode = "local"
    s.cfg.Config.Auth.Enabled = true
    s.cfg.Config.Auth.Passthrough = false
    s.cfg.Config.Auth.MasterKey = "fixture-root"
    s.cfg.Config.Auth.APIKeys = []config.AuthKeyConfig{
        {Key: "fixture-caller", Name: "ordinary", Unlimited: true},
        {Key: "fixture-named-master", Name: "master", Unlimited: true},
        {Key: "fixture-worker", Name: "worker", TeamID: "org-real", Unlimited: true},
    }
    s.cfg.Config.Correlation.TrustedTaskKeys = []string{"worker"}
    s.costTracker = cost.NewTracker(100)
    calls := make(chan harnessRPC863, 12)
    socket := startHarnessPrePeer863(t, func(call harnessRPC863) any {
        calls <- call
        return "pass"
    })
    walDir := t.TempDir()
    s.harness = harness.NewManager()
    t.Cleanup(s.harness.Close)
    if err := s.harness.Configure(config.HarnessConfig{Enabled: true, SocketPath: socket, WALDir: walDir}); err != nil {
        t.Fatal(err)
    }
    s.buildMiddlewareChain()
    t.Cleanup(config.SetGlobalSnapshotForTest(s.cfg))
    handler := s.withMiddleware(s.handleChatCompletions)

    for _, tc := range []struct {
        name, credential, mode, category string
        status int
    }{
        {"ordinary metadata", "fixture-caller", "ordinary", "", 200},
        {"untrusted legacy", "fixture-caller", "legacy", "denied", 403},
        {"untrusted v1", "fixture-caller", "v1", "denied", 403},
        {"untrusted key named master", "fixture-named-master", "v1", "denied", 403},
        {"missing authenticated organization", "fixture-root", "v1", "invalid_input", 400},
        {"missing v1 identity", "fixture-worker", "missing", "invalid_input", 400},
        {"unknown schema", "fixture-worker", "unknown", "invalid_input", 400},
        {"conflicting aliases", "fixture-worker", "conflict", "invalid_input", 400},
        {"trusted legacy", "fixture-root", "legacy", "", 200},
        {"trusted v1", "fixture-worker", "v1", "", 200},
    } {
        t.Run(tc.name, func(t *testing.T) {
            before := provider.calls
            req := fp002ChatRequest(tc.mode)
            req.Header.Set("Authorization", "Bearer "+tc.credential)
            req.Header.Set("X-Request-ID", "request-"+strings.ReplaceAll(tc.name, " ", "-"))
            rec := httptest.NewRecorder()
            handler(rec, req)
            if rec.Code != tc.status {
                t.Fatalf("HTTP status = %d, want %d; body: %s", rec.Code, tc.status, rec.Body)
            }
            if tc.category != "" {
                if provider.calls != before || !strings.Contains(rec.Body.String(), `"`+tc.category+`"`) {
                    t.Fatalf("rejection dispatched provider or lacked error category: calls %d -> %d, body %s", before, provider.calls, rec.Body)
                }
            } else if provider.calls != before+1 {
                t.Fatalf("provider dispatches = %d, want %d", provider.calls, before+1)
            }
        })
    }
    if summary := s.costTracker.Summary(); summary.TaskAttributed != 2 || summary.TaskUnattributed != 1 {
        t.Fatalf("expected two attributed and one ordinary settlement: %+v", summary)
    }
    replay := fp002ChatRequest("v1")
    replay.Header.Set("Authorization", "Bearer fixture-worker")
    replay.Header.Set("X-Request-ID", "request-v1-replay")
    rec := httptest.NewRecorder()
    handler(rec, replay)
    if summary := s.costTracker.Summary(); rec.Code != 200 || summary.TotalRequests != 3 || summary.TaskAttributed != 2 || summary.TaskQuarantined != 0 {
        t.Fatalf("expected v1 replay to succeed without another settlement: status %d, summary %+v", rec.Code, summary)
    }
    rows, n := s.costTracker.Ledger("worker", time.Time{}, time.Time{}, 0, 10)
    if n != 1 || rows[0].Schema != taskidentity.SettlementSchema || rows[0].Task == nil || rows[0].Task.OrganizationID != "org-real" || rows[0].Task.RequestID != "request-trusted-v1" {
        t.Fatalf("expected one internal v1 settlement for authenticated organization: %+v", rows)
    }
    seen := map[string]bool{}
    timeout := time.After(2*time.Second)
    v1Posts := 0
    for i := 0; i < 6; i++ {
        select {
        case call := <-calls:
            if _, present := call.Params["task_identity"]; present {
                t.Errorf("legacy UDS %s leaked task_identity", call.Method)
            }
            if _, present := call.Params["schema"]; present {
                t.Errorf("legacy UDS %s leaked schema", call.Method)
            }
            if call.Params["request_id"] == "request-v1-replay" && call.Method == "post_llm" {
                t.Fatal("v1 replay emitted a duplicate post_llm")
            }
            switch call.Method {
            case "pre_llm":
                if call.Params["request_id"] != "request-trusted-v1" {
                    continue
                }
            case "post_llm":
                if call.Params["tenant_id"] != "org-real" {
                    continue
                }
                if call.Params["request_id"] != "gw-task-v1:190f6820b7d93f3ec663cd11abccf4edbc3b0c0d720d407dff30a2064d7a174c" {
                    t.Errorf("unexpected v1 socket delivery ID: %v", call.Params["request_id"])
                }
            }
            if call.Method == "pre_llm" && (call.Params["graph_id"] != "" || call.Params["session_id"] != "session-1") {
                t.Errorf("pre_llm conflated graph/session with work item: %+v", call.Params)
            }
            if call.Method == "post_llm" {
                v1Posts++
                trace, _ := call.Params["trace_context"].(map[string]any)
                if call.Params["tenant_id"] != "org-real" || trace["work_item_id"] != "work-1" || trace["dispatch_id"] != "attempt-1" {
                    t.Errorf("post_llm lost legacy attribution: %+v", call.Params)
                }
            }
            seen[call.Method] = true
        case <-timeout:
            t.Fatal("timed out waiting for Harness fixtures")
        }
    }
    if !seen["pre_llm"] || v1Posts != 1 {
        t.Fatalf("expected one compatible v1-derived legacy post: %v, posts %d", seen, v1Posts)
    }
    select {
    case call := <-calls:
        t.Fatalf("unexpected extra Harness call: %s, request %v", call.Method, call.Params["request_id"])
    case <-time.After(100*time.Millisecond):
    }
}

func TestFP002LegacySocketSettlementsSeparateOrganizations(t *testing.T) {
    s := fp002SettlementServer(t)
    s.cfg.Config.Routing.Mode = "local"
    s.cfg.Config.Auth.APIKeys = append(s.cfg.Config.Auth.APIKeys,
        config.AuthKeyConfig{Key: "fixture-other", Name: "other", TeamID: "org-other", Unlimited: true})
    s.cfg.Config.Correlation.TrustedTaskKeys = append(s.cfg.Config.Correlation.TrustedTaskKeys, "other")
    provider := &fp002Provider{mockProvider: mockProvider{name: "fusion-mlx", healthy: true}}
    s.pool.Register("fusion-mlx", provider, config.BackendConfig{Enabled: true, Type: "fusion-mlx"})
    events := make(chan harnessRPC863, 2)
    socket := startHarnessPrePeer863(t, func(call harnessRPC863) any {
        if call.Method == "post_llm" {
            events <- call
        }
        return "pass"
    })
    walDir := t.TempDir()
    s.harness = harness.NewManager()
    t.Cleanup(s.harness.Close)
    if err := s.harness.Configure(config.HarnessConfig{Enabled: true, SocketPath: socket, WALDir: walDir}); err != nil {
        t.Fatal(err)
    }
    s.buildMiddlewareChain()
    handler := s.withMiddleware(s.handleChatCompletions)
    for _, key := range []string{"fixture-worker", "fixture-other"} {
        req := fp002ChatRequest("v1")
        req.Header.Set("Authorization", "Bearer "+key)
        req.Header.Set("X-Request-ID", "shared-client-id")
        req.Header.Set("X-Fusion-Agent", "unverified-worker")
        rec := httptest.NewRecorder()
        handler(rec, req)
        if rec.Code != http.StatusOK || rec.Header().Get("X-Request-ID") != "shared-client-id" {
            t.Fatalf("public response changed: %d %v %s", rec.Code, rec.Header(), rec.Body)
        }
    }
    want := map[string]string{
        "org-real": "gw-task-v1:190f6820b7d93f3ec663cd11abccf4edbc3b0c0d720d407dff30a2064d7a174c",
        "org-other": "gw-task-v1:031ea09b59718407c5e3057f74f84f8d55f0ccf6f7f92c5bae65481d47a4bc99",
    }
    for range 2 {
        select {
        case event := <-events:
            organization, _ := event.Params["tenant_id"].(string)
            if expected, ok := want[organization]; !ok || event.Params["request_id"] != expected {
                t.Errorf("unexpected legacy socket delivery for %q: %v", organization, event.Params["request_id"])
            }
            if event.Params["schema"] != nil || event.Params["task_identity"] != nil {
                t.Errorf("unexpected authenticated settlement fields on legacy socket: %+v", event.Params)
            }
            delete(want, organization)
        case <-time.After(2*time.Second):
            t.Fatal("timed out waiting for legacy settlement deliveries")
        }
    }
    for _, key := range []string{"worker", "other"} {
        rows, n := s.costTracker.Ledger(key, time.Time{}, time.Time{}, 0, 10)
        if n != 1 || rows[0].Task == nil || rows[0].Task.RequestID != "shared-client-id" {
            t.Fatalf("internal settlement request identity changed for %s: %+v", key, rows)
        }
    }
    t.Run("legacy delivery namespace", func(t *testing.T) {
        const v1ID = "gw-task-v1:190f6820b7d93f3ec663cd11abccf4edbc3b0c0d720d407dff30a2064d7a174c"
        delivered := map[string]bool{v1ID: true}
        for _, id := range []string{"ordinary-id", v1ID, "gw-legacy:" + v1ID} {
            req := fp002ChatRequest("ordinary")
            req.Header.Set("Authorization", "Bearer fixture-worker")
            req.Header.Set("X-Request-ID", id)
            rec := httptest.NewRecorder()
            handler(rec, req)
            if rec.Code != http.StatusOK || rec.Header().Get("X-Request-ID") != id {
                t.Fatalf("public request ID changed: %d %v %s", rec.Code, rec.Header(), rec.Body)
            }
            select {
            case event := <-events:
                delivery, _ := event.Params["request_id"].(string)
                if delivery == "" || delivered[delivery] || (id == "ordinary-id" && delivery != id) {
                    t.Errorf("incompatible or shared delivery ID %q for public ID %q", delivery, id)
                }
                delivered[delivery] = true
            case <-time.After(2*time.Second):
                t.Fatal("timed out waiting for ordinary settlement delivery")
            }
        }
    })
}

func fp002SettlementServer(t *testing.T) *Server {
    t.Helper()
    s := newTestServer()
    s.taskRegistry = NewTaskRegistry()
    s.cfg.Config.Auth.Enabled = true
    s.cfg.Config.Auth.Passthrough = false
    s.cfg.Config.Auth.APIKeys = []config.AuthKeyConfig{
        {Key: "fixture-worker", Name: "worker", TeamID: "org-real", Unlimited: true},
        {Key: "fixture-unbound", Name: "unbound", Unlimited: true},
    }
    s.cfg.Config.Correlation.TrustedTaskKeys = []string{"worker", "unbound"}
    s.costTracker = cost.NewTracker(100)
    t.Cleanup(s.shutdownCancel)
    t.Cleanup(s.cache.Close)
    t.Cleanup(config.SetGlobalSnapshotForTest(s.cfg))
    return s
}

func fp002SettlementRequest(path, body string) *http.Request {
    req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
    req.Header = fp002ChatRequest("v1").Header
    req.Header.Set("Authorization", "Bearer fixture-worker")
    return req
}

func TestFP002TaskOrgRequiresCredentialBinding(t *testing.T) {
    s := fp002SettlementServer(t)
    s.cfg.Config.Routing.Mode = "local"
    s.cfg.Config.RBAC = config.RBACConfig{Enabled: true, DefaultRole: "editor"}
    s.cfg.Config.Team = config.TeamConfig{Enabled: true, DefaultTeam: "org-real"}
    provider := &fp002Provider{mockProvider: mockProvider{name: "fusion-mlx", healthy: true}}
    s.pool.Register("fusion-mlx", provider, config.BackendConfig{Enabled: true, Type: "fusion-mlx"})
    s.buildMiddlewareChain()
    handler := s.withMiddleware(s.handleChatCompletions)
    for _, tc := range []struct{ credential string; status int }{
        {"fixture-unbound", http.StatusBadRequest},
        {"fixture-worker", http.StatusOK},
    } {
        req := fp002ChatRequest("v1")
        req.Header.Set("Authorization", "Bearer "+tc.credential)
        rec := httptest.NewRecorder()
        handler(rec, req)
        if rec.Code != tc.status {
            t.Errorf("HTTP status for %s = %d, want %d; body %s", tc.credential, rec.Code, tc.status, rec.Body)
        }
    }
    rows, n := s.costTracker.Ledger("worker", time.Time{}, time.Time{}, 0, 10)
    if provider.calls != 1 || n != 1 || rows[0].Task == nil || rows[0].Task.OrganizationID != "org-real" {
        t.Fatalf("only the explicitly bound key may dispatch and settle: provider calls %d, rows %+v", provider.calls, rows)
    }
}

func TestFP002TaskRejectsMalformedIdentityHeaders(t *testing.T) {
    s := fp002SettlementServer(t)
    s.cfg.Config.Routing.Mode = "local"
    provider := &fp002Provider{mockProvider: mockProvider{name: "fusion-mlx", healthy: true}}
    s.pool.Register("fusion-mlx", provider, config.BackendConfig{Enabled: true, Type: "fusion-mlx"})
    s.buildMiddlewareChain()
    for _, tc := range []struct {
        header string
        values []string
    }{
        {"X-Request-ID", []string{""}},
        {"X-Request-ID", []string{"request,other"}},
        {"X-Request-ID", []string{"request", "other"}},
        {"X-Request-ID", []string{strings.Repeat("r", 257)}},
        {"X-Fusion-Idempotency-Key", []string{"invalid\xff"}},
    } {
        req := fp002ChatRequest("v1")
        req.Header.Set("Authorization", "Bearer fixture-worker")
        req.Header.Del(tc.header)
        for _, value := range tc.values {
            req.Header.Add(tc.header, value)
        }
        rec := httptest.NewRecorder()
        s.withMiddleware(s.handleChatCompletions)(rec, req)
        if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"invalid_input"`) {
            t.Errorf("invalid %s %q got status %d, body %s", tc.header, tc.values, rec.Code, rec.Body)
        }
    }
    if provider.calls != 0 {
        t.Errorf("malformed declarations dispatched %d upstream calls", provider.calls)
    }
}

func TestFP002TaskCacheReplayAndProviderConflict(t *testing.T) {
    s := fp002SettlementServer(t)
    s.cfg.Config.Routing.Mode = "cloud"
    s.cfg.Config.Cache.Enabled = true
    s.cache.Close()
    s.cache = cache.New(s.cfg.Config.Cache)
    t.Cleanup(s.cache.Close)
    s.cfg.Config.Backends = make(map[string]config.BackendConfig)
    for _, name := range []string{"fixture-cloud-a", "fixture-cloud-b"} {
        cfg := config.BackendConfig{Enabled: true, Type: "openai"}
        s.cfg.Config.Backends[name] = cfg
        s.pool.Register(name, &fp002Provider{mockProvider: mockProvider{name: name, healthy: true}}, cfg)
    }
    s.buildMiddlewareChain()
    handler := s.withMiddleware(s.handleChatCompletions)
    call := func(provider, requestID, cacheStatus string) *httptest.ResponseRecorder {
        t.Helper()
        req := fp002SettlementRequest("/v1/chat/completions", `{"model":"`+provider+`/m","messages":[{"role":"user","content":"a prompt with a tokenizer estimate different from upstream usage"}]}`)
        req.Header.Set("X-Request-ID", requestID)
        rec := httptest.NewRecorder()
        handler(rec, req)
        if rec.Code != http.StatusOK || rec.Header().Get("X-Cache") != cacheStatus {
            t.Fatalf("status %d, X-Cache %q (want %s), response %s", rec.Code, rec.Header().Get("X-Cache"), cacheStatus, rec.Body)
        }
        return rec
    }
    live := call("fixture-cloud-a", "live", "MISS")
    replay := call("fixture-cloud-a", "replay", "HIT")
    if strings.TrimSpace(live.Body.String()) != strings.TrimSpace(replay.Body.String()) {
        t.Errorf("exact cache response changed: live %s, cached %s", live.Body, replay.Body)
    }
    if summary := s.costTracker.Summary(); summary.TotalTokens != 10 || summary.TotalRequests != 1 || summary.TaskQuarantined != 0 {
        t.Errorf("identical cache replay must match actual usage without conflict: %+v", summary)
    }
    call("fixture-cloud-b", "different-provider", "MISS")
    if summary := s.costTracker.Summary(); summary.TotalRequests != 1 || summary.TaskQuarantined != 1 {
        t.Errorf("same model and usage returned by a different provider must conflict: %+v", summary)
    }
}

type fp002NativeStream struct {
    mockProvider
    events chan adapter.AnthropicStreamEvent
}

func (p *fp002NativeStream) Messages(context.Context, *adapter.AnthropicRequest) (*adapter.AnthropicResponse, error) {
    return &adapter.AnthropicResponse{}, nil
}

func (p *fp002NativeStream) StreamMessages(context.Context, *adapter.AnthropicRequest) (<-chan adapter.AnthropicStreamEvent, error) {
    return p.events, nil
}

func TestFP002TaskStreamIncompleteLeavesLogicalSettlementOpen(t *testing.T) {
    for _, mode := range []string{"plain EOF", "plain write failure", "plain watchdog", "resumable EOF", "native EOF", "native aggregate EOF"} {
        t.Run(mode, func(t *testing.T) {
            s := fp002SettlementServer(t)
            s.cfg.Config.Routing.Mode = "local"
            s.cfg.Config.Routing.Stream.KeepaliveInterval = 0
            s.buildMiddlewareChain()
            if mode == "resumable EOF" {
                s.cfg.Config.Routing.Stream.ResumeEnabled = true
                s.streamBuffers = NewStreamBufferStore(16, 1<<20, 0, time.Minute)
            }
            if mode == "plain watchdog" {
                s.cfg.Config.Routing.Stream.KeepaliveInterval = time.Millisecond
                s.cfg.Config.Routing.Stream.IdleTimeout = 25*time.Millisecond
            }
            chat := &mockProvider{name: "fusion-mlx", healthy: true}
            native := &fp002NativeStream{mockProvider: *chat}
            var provider adapter.Provider = chat
            handler := s.withMiddleware(s.handleChatCompletions)
            path, body := "/v1/chat/completions", `{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`
            if strings.HasPrefix(mode, "native ") {
                provider = native
                handler = s.withMiddleware(s.handleAnthropicMessages)
                path, body = "/v1/messages", `{"model":"m","stream":true,"max_tokens":20,"messages":[{"role":"user","content":"hi"}]}`
                if mode == "native aggregate EOF" {
                    body = strings.Replace(body, `"stream":true`, `"stream":false`, 1)
                }
            }
            s.pool.Register("fusion-mlx", provider, config.BackendConfig{Enabled: true, Type: "fusion-mlx"})
            for _, complete := range []bool{false, true, true} {
                if provider == native {
                    output := 1
                    if complete {
                        output = 3
                    }
                    native.events = make(chan adapter.AnthropicStreamEvent, 2)
                    native.events <- adapter.AnthropicStreamEvent{Type: "message_delta", Usage: &adapter.AnthropicUsage{InputTokens: 7, OutputTokens: output}}
                    if complete {
                        native.events <- adapter.AnthropicStreamEvent{Type: "message_stop"}
                    }
                    close(native.events)
                } else {
                    chat.streamCh = make(chan adapter.StreamChunk, 2)
                    chat.streamCh <- adapter.StreamChunk{Choices: []adapter.ChoiceDelta{{Delta: map[string]string{"content":"hi"}}}, Usage: &adapter.UsageResponse{PromptTokens: 7, CompletionTokens: 3, TotalTokens: 10}}
                    if complete {
                        chat.streamCh <- adapter.StreamChunk{Choices: []adapter.ChoiceDelta{{FinishReason: strPtr("stop")}}}
                    }
                    if complete || mode != "plain watchdog" {
                        close(chat.streamCh)
                    }
                }
                rec := httptest.NewRecorder()
                var w http.ResponseWriter = rec
                if !complete && mode == "plain write failure" {
                    w = &failingResponseWriterGW002{header: make(http.Header)}
                }
                handler(w, fp002SettlementRequest(path, body))
                if !complete && mode == "native aggregate EOF" {
                    if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "upstream closed without message_stop") {
                        t.Errorf("incomplete aggregate must report the upstream failure: status %d, body %s", rec.Code, rec.Body)
                    }
                } else if w == rec && rec.Code != http.StatusOK {
                    t.Fatalf("stream failed before forwarding: status %d, body %s", rec.Code, rec.Body)
                }
                summary := s.costTracker.Summary()
                if !complete && summary.TotalRequests != 0 {
                    t.Errorf("partial stream consumed the logical settlement: %+v", summary)
                }
                if complete && (summary.TotalRequests != 1 || summary.TotalTokens != 10 || summary.TaskQuarantined != 0) {
                    t.Errorf("complete retry must settle reported usage once without conflict: %+v", summary)
                }
            }
        })
    }
}

func TestFP002LegacyNativeAggregateKeepsEOFResponse(t *testing.T) {
    s := fp002SettlementServer(t)
    s.cfg.Config.Routing.Mode = "local"
    native := &fp002NativeStream{
        mockProvider: mockProvider{name: "fusion-mlx", healthy: true},
        events: make(chan adapter.AnthropicStreamEvent, 1),
    }
    native.events <- adapter.AnthropicStreamEvent{Type: "message_delta", Usage: &adapter.AnthropicUsage{InputTokens: 7, OutputTokens: 1}}
    close(native.events)
    s.pool.Register("fusion-mlx", native, config.BackendConfig{Enabled: true, Type: "fusion-mlx"})
    s.buildMiddlewareChain()
    req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"m","max_tokens":20,"messages":[{"role":"user","content":"hi"}]}`))
    req.Header = fp002ChatRequest("legacy").Header
    req.Header.Set("Authorization", "Bearer fixture-worker")
    rec := httptest.NewRecorder()
    s.withMiddleware(s.handleAnthropicMessages)(rec, req)
    var resp adapter.AnthropicResponse
    if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || rec.Code != http.StatusOK || resp.StopReason != "end_turn" {
        t.Fatalf("legacy aggregate EOF behavior changed: status %d, body %s, err %v", rec.Code, rec.Body, err)
    }
    if summary := s.costTracker.Summary(); summary.TotalRequests != 1 || summary.TotalTokens != 8 || summary.TaskAttributed != 1 {
        t.Errorf("legacy partial usage settlement changed: %+v", summary)
    }
}

func TestFP002SyntheticAuthenticatedSettlementEnvelope(t *testing.T) {
    type authenticatedTask struct {
        taskidentity.Identity
        TenantID string `json:"tenant_id"`
    }
    fixture := struct {
        harness.PostLLMEvent
        Schema       string            `json:"schema"`
        PromptTotal  int               `json:"prompt_total"`
        TaskIdentity authenticatedTask `json:"task_identity"`
    }{
        PostLLMEvent: harness.PostLLMEvent{
            RequestID: "request-41", Provider: "fixture-provider", Model: "fixture-model",
            MeteredTokens: 9, RawTokens: 12, CachedTokens: 3, CompletionTokens: 2,
            TraceContext: harness.TraceContext{
                WorkItemID: "legacy-graph-7", DispatchID: "dispatch-8", BrainMode: "fixture-mode", AgentName: "fixture-worker",
            },
        },
        Schema: taskidentity.SettlementSchema, PromptTotal: 10,
        TaskIdentity: authenticatedTask{
            Identity: taskidentity.Identity{
                Schema: taskidentity.Schema, TaskID: "task-11", WorkItemID: "work-item-13", OrganizationID: "org-17",
                WorkspaceID: "workspace-23", ProjectID: "project-29", AgentID: "agent-31", SessionID: "session-37",
                AttemptID: "attempt-39", IdempotencyKey: "dispatch-key-43", RequestID: "request-41", TraceID: "trace-47",
            },
            TenantID: "tenant-19",
        },
    }
    data, err := json.Marshal(fixture)
    if err != nil {
        t.Fatal(err)
    }
    golden, err := os.ReadFile("testdata/task-settlement-v1.json")
    if err != nil {
        t.Fatal(err)
    }
    var got, want map[string]any
    if err := json.Unmarshal(data, &got); err != nil {
        t.Fatal(err)
    }
    if err := json.Unmarshal(golden, &want); err != nil {
        t.Fatal(err)
    }
    if !reflect.DeepEqual(got, want) {
        t.Fatalf("future settlement envelope differs from canonical fixture\ngot: %s\nwant: %s", data, golden)
    }
}

func fp002ChatRequest(mode string) *http.Request {
    req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`))
    req.Header.Set("X-Fusion-Project-Id", "project-1")
    req.Header.Set("X-Fusion-Session-Id", "session-1")
    req.Header.Set("X-Fusion-Trace-Id", "trace-1")
    if mode == "ordinary" {
        return req
    }
    if mode == "legacy" {
        req.Header.Set("X-Fusion-Work-Item", "legacy-work")
        return req
    }
    req.Header.Set("X-Fusion-Task-Identity", "task.identity.v1")
    req.Header.Set("X-Fusion-Task-Id", "task-1")
    req.Header.Set("X-Fusion-Work-Item-Id", "work-1")
    req.Header.Set("X-Fusion-Workspace-Id", "workspace-1")
    req.Header.Set("X-Fusion-Agent-Id", "agent-version-1")
    req.Header.Set("X-Fusion-Attempt-Id", "attempt-1")
    req.Header.Set("X-Fusion-Idempotency-Key", "logical-1")
    req.Header.Set("X-Fusion-Organization-Id", "org-forged")
    switch mode {
    case "missing":
        req.Header.Del("X-Fusion-Task-Id")
    case "unknown":
        req.Header.Set("X-Fusion-Task-Identity", "task.identity.v2")
    case "conflict":
        req.Header.Set("X-Fusion-Work-Item", "other-work")
    }
    return req
}

func TestFP002SettlementUpdatesTaskBudgetOnce(t *testing.T) {
    s := budgetServer(t, "reject_402")
    s.costTracker = cost.NewTracker(100)
    events := make(chan harnessRPC863, 4)
    socket := startHarnessPrePeer863(t, func(call harnessRPC863) any {
        events <- call
        return "pass"
    })
    walDir := t.TempDir()
    s.harness = harness.NewManager()
    t.Cleanup(s.harness.Close)
    if err := s.harness.Configure(config.HarnessConfig{Enabled: true, SocketPath: socket, WALDir: walDir}); err != nil {
        t.Fatal(err)
    }
    ctx := budgetAdmitCtx(s, "budget-work", true)
    req := withTaskContext(httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil).WithContext(ctx), taskContext{
        WorkItemID: "budget-work", AttemptID: "a1", IdempotencyKey: "settle-key",
    })
    for i, tokens := range []int{8, 8, 99} {
        delivery := req.Clone(ctx)
        delivery = withTaskContext(delivery, taskContextFromCtx(req.Context()))
        delivery.Header.Set("X-Request-ID", []string{"first", "replay", "conflict"}[i])
        entry := middleware.InitRequestLog(delivery)
        s.recordLLMAndCharge(middleware.WithRequestLogContext(delivery, entry).Context(), "local", "m", tokens, 3)
    }
    select {
    case <-events:
    case <-time.After(time.Second):
        t.Fatal("first settlement not delivered to Harness")
    }
    select {
    case event := <-events:
        t.Errorf("duplicate or conflicting settlement delivered to Harness: %+v", event)
    case <-time.After(100*time.Millisecond):
    }
    state := s.taskLedger.check("budget-work", 1000, 0, 0.8)
    if state.remainTokens != 989 {
        t.Fatalf("task remaining tokens = %d, want 989", state.remainTokens)
    }
    if summary := s.costTracker.Summary(); summary.TotalRequests != 1 || summary.TaskQuarantined != 1 {
        t.Fatalf("unexpected settlement counts: %+v", summary)
    }
}

func TestFP002TaskBudgetNamespacesDoNotShareSpend(t *testing.T) {
    // This is a legal legacy header and was the v1 key for the scope below.
    const legacyID = "v1:f0d4c92fcea6264774c620e2b4b870c9ced442a58456f008471bc5d6814788b6"
    for _, mode := range []string{"memory", "durable"} {
        t.Run(mode, func(t *testing.T) {
            var s *Server
            var path string
            if mode == "durable" {
                s, path = durableBudgetServer(t, "reject_402")
            } else {
                s = budgetServer(t, "reject_402")
            }
            ctx := budgetAdmitCtx(s, legacyID, true)
            s.taskBudgetRecord(ctx, taskContext{WorkItemID: legacyID, AttemptID: "legacy-attempt"}, 1000, 0, 0)
            req := fp002ChatRequest("v1")
            v1ctx := config.WithSnapshot(req.Context(), s.cfg)
            v1ctx = middleware.ContextWithPrincipal(v1ctx, &middleware.Principal{
                KeyConfig: &config.AuthKeyConfig{Name: "worker", TeamID: "org-real"}, Team: &middleware.TeamInfo{ID: "org-real"},
            })
            req = withTaskContext(req.WithContext(v1ctx), parseTaskContext(req))
            admitted, tc, ok := admitTaskIdentity(httptest.NewRecorder(), req, s.cfg.Config.Correlation.TrustedTaskKeys)
            if !ok || !s.taskBudgetAdmit(admitted.Context(), httptest.NewRecorder(), &router.RouteRequest{Model: "m"}) {
                t.Fatal("v1 budget inherited an unrelated legacy balance")
            }
            s.taskBudgetRecord(admitted.Context(), tc, 50, 0, 0)
            if mode == "durable" {
                if err := s.budgetJournal.Close(); err != nil {
                    t.Fatal(err)
                }
                // Compact after loading the prior records, then reopen and verify both balances.
                journal, err := budgetjournal.Open(path, 1)
                if err != nil {
                    t.Fatal(err)
                }
                t.Cleanup(func() { _ = journal.Close() })
                if err := journal.Append(budgetjournal.Record{TaskID: legacyID, AttemptID: "noop", Kind: budgetjournal.KindRelease}); err != nil {
                    t.Fatal(err)
                }
                if err := journal.Close(); err != nil {
                    t.Fatal(err)
                }
                reopened, err := budgetjournal.Open(path, 1<<20)
                if err != nil {
                    t.Fatal(err)
                }
                t.Cleanup(func() { _ = reopened.Close() })
                s.budgetJournal = reopened
                legacy, _ := reopened.Entry(legacyID)
                versioned, _ := reopened.Entry(taskBudgetKey(tc))
                if legacy.SettledTokens != 1000 || versioned.SettledTokens != 50 || len(versioned.Reservations) != 0 {
                    t.Fatalf("durable replay merged or lost spend: legacy %+v, v1 %+v", legacy, versioned)
                }
            }
            rec := httptest.NewRecorder()
            if s.taskBudgetAdmit(ctx, rec, &router.RouteRequest{Model: "m"}) || rec.Code != http.StatusPaymentRequired {
                t.Fatalf("legacy balance no longer denies admission: %d %s", rec.Code, rec.Body)
            }
        })
    }
}

func TestFP002DurableReplayReleasesOnlyItsOwnReservation(t *testing.T) {
    s, _ := durableBudgetServer(t, "reject_402")
    s.costTracker = cost.NewTracker(100)
    var taskID string
    for _, tokens := range []int{8, 8, 99} {
        req := fp002ChatRequest("v1")
        ctx := config.WithSnapshot(req.Context(), s.cfg)
        ctx = middleware.ContextWithPrincipal(ctx, &middleware.Principal{
            KeyConfig: &config.AuthKeyConfig{Name: "worker", TeamID: "org-real"}, Team: &middleware.TeamInfo{ID: "org-real"},
        })
        req = withTaskContext(req.WithContext(ctx), parseTaskContext(req))
        rec := httptest.NewRecorder()
        admitted, tc, ok := admitTaskIdentity(rec, req, s.cfg.Config.Correlation.TrustedTaskKeys)
        if !ok || !s.taskBudgetAdmit(admitted.Context(), rec, &router.RouteRequest{Model: "m"}) {
            t.Fatalf("fixture did not reserve: %d %s", rec.Code, rec.Body)
        }
        taskID = taskBudgetKey(tc)
        s.recordLLMAndCharge(admitted.Context(), "local", "m", tokens, 3)
    }
    entry, ok := s.budgetJournal.Entry(taskID)
    if !ok || entry.SettledTokens != 11 || len(entry.Reservations) != 0 {
        t.Fatalf("want one settlement and no replay reservation leak, got %+v", entry)
    }
}

func TestFP002IncompleteUsageDoesNotConsumeSettlementKey(t *testing.T) {
    s, _ := durableBudgetServer(t, "reject_402")
    s.costTracker = cost.NewTracker(100)
    ctx := durableAdmitCtx(s, "incomplete-work", "attempt-1", 30)
    req := withTaskContext(httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil).WithContext(ctx), taskContext{
        WorkItemID: "incomplete-work", AttemptID: "attempt-1", IdempotencyKey: "logical-incomplete",
    })
    ctx = req.Context()
    if !s.taskBudgetAdmit(ctx, httptest.NewRecorder(), &router.RouteRequest{Model: "m"}) {
        t.Fatal("fixture did not reserve")
    }
    s.recordLLMAndCharge(context.WithValue(ctx, attemptJournalIncompleteKey{}, true), "local", "m", 8, 0)
    s.recordLLMAndCharge(ctx, "local", "m", 8, 3)
    entry, ok := s.budgetJournal.Entry("incomplete-work")
    if summary := s.costTracker.Summary(); !ok || entry.SettledTokens != 11 || len(entry.Reservations) != 0 || summary.TaskQuarantined != 0 {
        t.Fatalf("complete retry did not settle reserved usage: %+v, summary %+v", entry, summary)
    }
}

func TestFP002LegacyDurableAttemptKeyStaysStable(t *testing.T) {
    s, _ := durableBudgetServer(t, "reject_402")
    ctx := budgetAdmitCtx(s, "legacy-work", true)
    req := fp002ChatRequest("legacy").WithContext(ctx)
    req.Header.Set("X-Fusion-Idempotency-Key", "legacy-key")
    req.Header.Set("X-Fusion-Attempt-Id", "legacy-attempt")
    req = withTaskContext(req, parseTaskContext(req))
    r, tc, ok := admitTaskIdentity(httptest.NewRecorder(), req, s.cfg.Config.Correlation.TrustedTaskKeys)
    if !ok || taskBudgetAttemptKey(r.Context(), tc) != "legacy-attempt" {
        t.Fatalf("legacy durable attempt changed: %q", taskBudgetAttemptKey(r.Context(), tc))
    }
}
