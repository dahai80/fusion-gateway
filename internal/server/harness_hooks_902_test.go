package server

// #902 (RFC-012): post_llm producer completeness — the event must carry the
// explicit prompt/completion split, the trusted tenant identity, and the
// brain/worker attribution resolved from trusted task headers, so the
// Harness ledger can serve the Console accounting contract (8-in/3-out
// worker event lands as 8/3 in the right tenant + worker bucket).

import (
    "net/http"
    "net/http/httptest"
    "testing"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/harness"
    "github.com/fusion-gateway/fusion-gateway/internal/middleware"
)

func Test902PostLLMEventCarriesSplitTokensTenantAndWorker(t *testing.T) {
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

    req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
    entry := middleware.InitRequestLog(req)
    entry.ChannelName = "fusion-mlx"
    ctx := harnessWithStart(req.Context(), time.Now().Add(-25*time.Millisecond))
    ctx = middleware.WithRequestLogContext(req.WithContext(ctx), entry).Context()
    // Trusted caller (master) with a team: tenant identity comes from the
    // authenticated principal, never from a bare header.
    ctx = middleware.ContextWithPrincipal(ctx, &middleware.Principal{
        IsMaster: true,
        Team:     &middleware.TeamInfo{ID: "tenant-9"},
    })
    req = req.WithContext(ctx)
    // Trusted task headers carry brain/worker attribution into the event.
    req = withTaskContext(req, taskContext{
        WorkItemID: "wi-1", AttemptID: "a1",
        AgentName: "brain-coder", BrainMode: "worker",
    })
    s.recordLLMAndCharge(req.Context(), "local", "test-model", 8, 3)

    select {
    case event := <-events:
        if event.PromptTokens != 8 || event.CompletionTokens != 3 {
            t.Fatalf("split tokens missing: prompt=%d completion=%d", event.PromptTokens, event.CompletionTokens)
        }
        if event.TenantID != "tenant-9" {
            t.Fatalf("tenant: want tenant-9, got %q", event.TenantID)
        }
        if event.RawTokens != 11 || event.MeteredTokens != 11 {
            t.Fatalf("aggregate tokens drifted: raw=%d metered=%d", event.RawTokens, event.MeteredTokens)
        }
        if event.TraceContext.AgentName != "brain-coder" || event.TraceContext.BrainMode != "worker" {
            t.Fatalf("worker attribution missing: agent=%q brain=%q", event.TraceContext.AgentName, event.TraceContext.BrainMode)
        }
        if event.TraceContext.WorkItemID != "wi-1" || event.TraceContext.DispatchID != "a1" {
            t.Fatalf("work attribution drifted: %+v", event.TraceContext)
        }
    case <-time.After(time.Second):
        t.Fatal("post_llm event not emitted")
    }
    _ = listener.Close()
}

func Test902UnattributedPostLLMStaysAnonymous(t *testing.T) {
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

    req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
    entry := middleware.InitRequestLog(req)
    ctx := harnessWithStart(req.Context(), time.Now())
    ctx = middleware.WithRequestLogContext(req.WithContext(ctx), entry).Context()
    req = req.WithContext(ctx)
    // No task headers at all: worker fields stay empty, tenant falls back to
    // the anonymous key name — never guessed.
    s.recordLLMAndCharge(req.Context(), "local", "test-model", 8, 3)

    select {
    case event := <-events:
        if event.TenantID != "anonymous" {
            t.Fatalf("tenant fallback: want anonymous, got %q", event.TenantID)
        }
        if event.TraceContext.AgentName != "" || event.TraceContext.BrainMode != "" {
            t.Fatalf("worker attribution must not be guessed: %+v", event.TraceContext)
        }
    case <-time.After(time.Second):
        t.Fatal("post_llm event not emitted")
    }
    _ = listener.Close()
}
