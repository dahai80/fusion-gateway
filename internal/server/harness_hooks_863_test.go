package server

import (
    "bufio"
    "context"
    "encoding/json"
    "net"
    "net/http"
    "net/http/httptest"
    "os"
    "path/filepath"
    "strings"
    "sync"
    "testing"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/adapter"
    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/harness"
    "github.com/fusion-gateway/fusion-gateway/internal/middleware"
    "github.com/fusion-gateway/fusion-gateway/internal/router"
    "github.com/fusion-gateway/fusion-gateway/internal/tokenizer"
)

type harnessRPC863 struct {
    JSONRPC string         `json:"jsonrpc"`
    ID      int64          `json:"id"`
    Method  string         `json:"method"`
    Params  map[string]any `json:"params"`
}

func startHarnessPrePeer863(t *testing.T, handler func(harnessRPC863) any) string {
    t.Helper()
    dir, err := os.MkdirTemp("/tmp", "fg-863-server-")
    if err != nil {
        t.Fatal(err)
    }
    path := filepath.Join(dir, "h.sock")
    listener, err := net.Listen("unix", path)
    if err != nil {
        t.Fatal(err)
    }
    var wg sync.WaitGroup
    wg.Add(1)
    go func() {
        defer wg.Done()
        for {
            conn, err := listener.Accept()
            if err != nil {
                return
            }
            wg.Add(1)
            go func() {
                defer wg.Done()
                defer conn.Close()
                scanner := bufio.NewScanner(conn)
                for scanner.Scan() {
                    var call harnessRPC863
                    if json.Unmarshal(scanner.Bytes(), &call) != nil {
                        return
                    }
                    if call.Method == "hello" {
                        _ = json.NewEncoder(conn).Encode(map[string]any{"jsonrpc": "2.0", "id": call.ID, "ok": true, "protocol": "fusion-telemetry", "version": "1.0"})
                        continue
                    }
                    _ = json.NewEncoder(conn).Encode(map[string]any{"jsonrpc": "2.0", "id": call.ID, "ok": true, "verdict": handler(call), "event_id": call.Params["request_id"]})
                }
            }()
        }
    }()
    t.Cleanup(func() {
        _ = listener.Close()
        _ = os.RemoveAll(dir)
        wg.Wait()
    })
    return path
}

func Test863ChatPreLLMBudgetDenied(t *testing.T) {
    socketPath := startHarnessPrePeer863(t, func(call harnessRPC863) any {
        if call.Method != "pre_llm" {
            t.Errorf("unexpected method %q", call.Method)
        }
        return "block"
    })
    provider := &mockProvider{name: "fusion-mlx", healthy: true, chatResp: &adapter.ChatResponse{Model: "test-model"}}
    s := newTestServerWithProvider("fusion-mlx", provider)
    s.router.SetLocalReady(true)
    s.harness = harness.NewManager()
    t.Cleanup(s.harness.Close)
    if err := s.harness.Configure(config.HarnessConfig{Enabled: true, SocketPath: socketPath, WALDir: t.TempDir(), Timeout: 50 * time.Millisecond}); err != nil {
        t.Fatal(err)
    }
    req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"test-model","messages":[{"role":"user","content":"hello"}]}`))
    rec := httptest.NewRecorder()
    s.handleChatCompletions(rec, req)
    if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "L3_GLOBAL_BUDGET_EXHAUSTED") {
        t.Fatalf("budget denial not surfaced: %d %s", rec.Code, rec.Body.String())
    }
}

func Test863RiskPolicyRequiresTrustedTaskCaller(t *testing.T) {
    socketPath := shortServerSocket863(t)
    s := newTestServerIdentity()
    s.harness = harness.NewManager()
    t.Cleanup(s.harness.Close)
    if err := s.harness.Configure(config.HarnessConfig{Enabled: true, SocketPath: socketPath, WALDir: t.TempDir(), Timeout: 10 * time.Millisecond}); err != nil {
        t.Fatal(err)
    }
    s.cfg.Config.Correlation.TrustedTaskKeys = []string{"worker"}
    chatReq := &adapter.ChatRequest{Model: "test-model", Messages: []adapter.ChatMessage{{Role: "user", Content: "hello"}}}
    req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
    req.Header.Set("X-Fusion-Risk", "high")
    if !s.preLLMHarness(req.Context(), httptest.NewRecorder(), req, chatReq, tokenizer.TokenBudget{}) {
        t.Fatal("untrusted caller imposed a fail-closed outage on a low-risk request")
    }
    trusted := withTaskContext(req, taskContext{WorkItemID: "work-1"})
    ctx := middleware.ContextWithPrincipal(trusted.Context(), &middleware.Principal{KeyConfig: &config.AuthKeyConfig{Name: "worker"}})
    rec := httptest.NewRecorder()
    if s.preLLMHarness(ctx, rec, trusted, chatReq, tokenizer.TokenBudget{}) {
        t.Fatal("trusted high-risk request did not fail closed")
    }
    if rec.Code != http.StatusServiceUnavailable {
        t.Fatalf("unexpected high-risk failure status: %d", rec.Code)
    }
}

func Test863RecordAndChargeEmitsPostWithoutCostTracker(t *testing.T) {
    dir, err := os.MkdirTemp("/tmp", "fg-863-post-")
    if err != nil {
        t.Fatal(err)
    }
    path := filepath.Join(dir, "h.sock")
    listener, err := net.Listen("unix", path)
    if err != nil {
        t.Fatal(err)
    }
    events := make(chan harness.PostLLMEvent, 1)
    go func() {
        conn, acceptErr := listener.Accept()
        if acceptErr != nil {
            return
        }
        defer conn.Close()
        scanner := bufio.NewScanner(conn)
        for scanner.Scan() {
            var request struct {
                JSONRPC string                `json:"jsonrpc"`
                ID      int64                 `json:"id"`
                Method  string                `json:"method"`
                Params  harness.PostLLMEvent `json:"params"`
            }
            if json.Unmarshal(scanner.Bytes(), &request) != nil {
                return
            }
            if request.JSONRPC != "2.0" || request.Method != "post_llm" || request.ID == 0 {
                continue
            }
            events <- request.Params
            _ = json.NewEncoder(conn).Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "ok": true, "event_id": request.Params.RequestID})
        }
    }()
    t.Cleanup(func() { _ = listener.Close(); _ = os.RemoveAll(dir) })
    s := newTestServer()
    s.costTracker = nil
    walDir := t.TempDir()
    s.harness = harness.NewManager()
    if err := s.harness.Configure(config.HarnessConfig{Enabled: true, SocketPath: path, WALDir: walDir, RetryBackoff: time.Millisecond}); err != nil {
        t.Fatal(err)
    }
    t.Cleanup(s.harness.Close)
    start := time.Now().Add(-25 * time.Millisecond)
    ctx := harnessWithStart(context.Background(), start)
    httpReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
    entry := middleware.InitRequestLog(httpReq)
    entry.ChannelName = "fusion-mlx"
    ctx = middleware.WithRequestLogContext(httpReq.WithContext(ctx), entry).Context()
    s.recordLLMAndCharge(ctx, string(router.LocalBackend), "test-model", 8, 3)
    select {
    case event := <-events:
        if event.Provider != "fusion-mlx" || event.Model != "test-model" || event.RawTokens != 11 || event.MeteredTokens != 11 || event.GenerationDurationMS < 20 {
            t.Fatalf("wrong post_llm event: %#v", event)
        }
    case <-time.After(time.Second):
        t.Fatal("post_llm event not emitted when cost tracker is nil")
    }
}

func Test863GenericCostSinkDoesNotEmitPost(t *testing.T) {
    socketPath := shortServerSocket863(t)
    events := make(chan harness.PostLLMEvent, 1)
    listener := startHarnessPostPeer863(t, socketPath, events)
    s := newTestServer()
    s.harness = harness.NewManager()
    t.Cleanup(s.harness.Close)
    if err := s.harness.Configure(config.HarnessConfig{Enabled: true, SocketPath: socketPath, WALDir: t.TempDir(), RetryBackoff: time.Millisecond}); err != nil {
        t.Fatal(err)
    }
    s.recordAndCharge(harnessWithStart(context.Background(), time.Now()), "cloud", "embedding-model", 8, 0)
    select {
    case event := <-events:
        t.Fatalf("generic cost sink emitted LLM event: %#v", event)
    case <-time.After(100 * time.Millisecond):
    }
    _ = listener.Close()
}

func Test863CachedResponseEmitsPostWithoutCostTracker(t *testing.T) {
    socketPath := shortServerSocket863(t)
    events := make(chan harness.PostLLMEvent, 1)
    listener := startHarnessPostPeer863(t, socketPath, events)
    s := newTestServer()
    s.costTracker = nil
    s.harness = harness.NewManager()
    t.Cleanup(s.harness.Close)
    if err := s.harness.Configure(config.HarnessConfig{Enabled: true, SocketPath: socketPath, WALDir: t.TempDir(), RetryBackoff: time.Millisecond}); err != nil {
        t.Fatal(err)
    }
    cached := []byte(`{"usage":{"prompt_tokens":8,"completion_tokens":3,"total_tokens":11}}`)
    s.meterCachedServed(harnessWithStart(context.Background(), time.Now()), cached, "local", "test-model")
    select {
    case event := <-events:
        if event.RawTokens != 11 || event.Model != "test-model" {
            t.Fatalf("wrong cached response event: %#v", event)
        }
    case <-time.After(time.Second):
        t.Fatal("cached response did not emit post_llm event")
    }
    _ = listener.Close()
}

