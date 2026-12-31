package server

import (
    "context"
    "encoding/json"
    "net/http"
    "net/http/httptest"
    "strings"
    "testing"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/adapter"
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
    s.harness = harness.NewManager()
    t.Cleanup(s.harness.Close)
    if err := s.harness.Configure(config.HarnessConfig{Enabled: true, SocketPath: socket, WALDir: t.TempDir()}); err != nil {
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
            if call.Params["request_id"] != "request-trusted-v1" {
                continue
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

func TestFP002TaskRequestIDRejectsMalformedDeclarations(t *testing.T) {
    s := fp002SettlementServer(t)
    s.cfg.Config.Routing.Mode = "local"
    provider := &fp002Provider{mockProvider: mockProvider{name: "fusion-mlx", healthy: true}}
    s.pool.Register("fusion-mlx", provider, config.BackendConfig{Enabled: true, Type: "fusion-mlx"})
    s.buildMiddlewareChain()
    for _, values := range [][]string{{""}, {"request,other"}, {"request", "other"}, {strings.Repeat("r", 257)}} {
        req := fp002ChatRequest("v1")
        req.Header.Set("Authorization", "Bearer fixture-worker")
        for _, value := range values {
            req.Header.Add("X-Request-ID", value)
        }
        rec := httptest.NewRecorder()
        s.withMiddleware(s.handleChatCompletions)(rec, req)
        if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"invalid_input"`) {
            t.Errorf("invalid X-Request-ID %q got status %d, body %s", values, rec.Code, rec.Body)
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
    for _, mode := range []string{"plain EOF", "plain write failure", "plain watchdog", "resumable EOF", "native EOF"} {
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
            if mode == "native EOF" {
                provider = native
                handler = s.withMiddleware(s.handleAnthropicMessages)
                path, body = "/v1/messages", `{"model":"m","stream":true,"max_tokens":20,"messages":[{"role":"user","content":"hi"}]}`
            }
            s.pool.Register("fusion-mlx", provider, config.BackendConfig{Enabled: true, Type: "fusion-mlx"})
            for _, complete := range []bool{false, true, true} {
                if mode == "native EOF" {
                    native.events = make(chan adapter.AnthropicStreamEvent, 2)
                    native.events <- adapter.AnthropicStreamEvent{Type: "message_delta", Usage: &adapter.AnthropicUsage{InputTokens: 7, OutputTokens: 3}}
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
                if w == rec && rec.Code != http.StatusOK {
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

func TestFP002SyntheticAuthenticatedSettlementEnvelope(t *testing.T) {
    identity := taskidentity.Identity{
        Schema: taskidentity.Schema, TaskID: "task-1", WorkItemID: "work-1", OrganizationID: "org-real",
        WorkspaceID: "workspace-1", ProjectID: "project-1", AgentID: "agent-version-1", SessionID: "session-1",
        AttemptID: "attempt-1", IdempotencyKey: "logical-1", RequestID: "request-1", TraceID: "trace-1",
    }
    fixture := struct {
        harness.PostLLMEvent
        Schema string `json:"schema"`
        TaskIdentity taskidentity.Identity `json:"task_identity"`
    }{
        PostLLMEvent: harness.PostLLMEvent{
            RequestID: "request-1", TraceContext: harness.TraceContext{WorkItemID: "work-1", DispatchID: "attempt-1"},
        },
        Schema: taskidentity.SettlementSchema, TaskIdentity: identity,
    }
    data, err := json.Marshal(fixture)
    if err != nil {
        t.Fatal(err)
    }
    var wire struct {
        Schema string `json:"schema"`
        RequestID string `json:"request_id"`
        TaskIdentity map[string]string `json:"task_identity"`
        TraceContext map[string]string `json:"trace_context"`
    }
    want := map[string]string{
        "schema": "task.identity.v1", "task_id": "task-1", "work_item_id": "work-1", "organization_id": "org-real",
        "workspace_id": "workspace-1", "project_id": "project-1", "agent_id": "agent-version-1", "session_id": "session-1",
        "attempt_id": "attempt-1", "idempotency_key": "logical-1", "request_id": "request-1", "trace_id": "trace-1",
    }
    if err := json.Unmarshal(data, &wire); err != nil || wire.Schema != "usage.settlement.v1" || wire.RequestID != want["request_id"] || len(wire.TaskIdentity) != len(want) || wire.TraceContext["work_item_id"] != "work-1" || wire.TraceContext["dispatch_id"] != "attempt-1" {
        t.Fatalf("invalid future authenticated settlement envelope: %s (%v)", data, err)
    }
    for key, value := range want {
        if wire.TaskIdentity[key] != value {
            t.Errorf("future task_identity %s = %q, want %q", key, wire.TaskIdentity[key], value)
        }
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
    s.harness = harness.NewManager()
    t.Cleanup(s.harness.Close)
    if err := s.harness.Configure(config.HarnessConfig{Enabled: true, SocketPath: socket, WALDir: t.TempDir()}); err != nil {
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
