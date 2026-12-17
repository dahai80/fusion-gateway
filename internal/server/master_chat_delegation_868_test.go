package server

import (
    "encoding/json"
    "io"
    "net/http"
    "net/http/httptest"
    "strings"
    "sync/atomic"
    "testing"

    "github.com/fusion-gateway/fusion-gateway/internal/adapter"
    "github.com/fusion-gateway/fusion-gateway/internal/cluster"
    "github.com/fusion-gateway/fusion-gateway/internal/config"
)

// healthyClusterDiscovery reports healthy nodes so the master delegation
// branch in tryClusterLocked admits chat requests (#868).
type healthyClusterDiscovery struct {
    mockClusterDiscovery
}

func (m *healthyClusterDiscovery) HealthyNodes() int {
    return 2
}

// masterDelegationServer spins up a fake master /v1/chat/completions endpoint
// that records hits and echoes a fixed OpenAI response.
type masterDelegationServer struct {
    hits     atomic.Int64
    lastPath atomic.Value
    lastBody atomic.Value
    status   int
}

func (m *masterDelegationServer) handler() http.Handler {
    mux := http.NewServeMux()
    mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
        m.hits.Add(1)
        m.lastPath.Store(r.URL.Path)
        b, _ := io.ReadAll(r.Body)
        m.lastBody.Store(string(b))
        if m.status != 0 {
            w.WriteHeader(m.status)
            _, _ = w.Write([]byte(`{"error":{"message":"master upstream failure"}}`))
            return
        }
        w.Header().Set("Content-Type", "application/json")
        _, _ = w.Write([]byte(`{"id":"chatcmpl-master-1","object":"chat.completion","created":1700000000,"model":"served-model","choices":[{"index":0,"message":{"role":"assistant","content":"from-master"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`))
    })
    return mux
}

func newMasterDelegationServer(t *testing.T, upstream *masterDelegationServer) *Server {
    t.Helper()
    master := httptest.NewServer(upstream.handler())
    t.Cleanup(master.Close)

    s := newTestServer()
    t.Cleanup(s.shutdownCancel)
    s.cfg.Config.Routing.Mode = "cloud"
    s.cfg.Config.Cluster.Enabled = true
    s.cfg.Config.Cluster.Mode = config.ClusterModeMaster
    s.cfg.Config.Cluster.Master.Address = master.URL
    s.cfg.Config.Cluster.Master.SharedToken = "tok-868"
    sel := &healthyClusterDiscovery{}
    s.clusterDiscovery = sel
    s.router.SetClusterSelector(sel)
    return s
}

func postChat868(s *Server, body string) *httptest.ResponseRecorder {
    req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
    req = req.WithContext(config.WithSnapshot(req.Context(), s.cfg))
    rec := httptest.NewRecorder()
    s.handleChatCompletions(rec, req)
    return rec
}

// #868: master chat delegation — chat with default cluster.mode=master must be
// forwarded to the master's /v1/chat/completions (master owns model-aware node
// selection), NOT pre-selected onto a node and NOT diverted to cloud.
func Test868_MasterDelegation_ChatsToMaster(t *testing.T) {
    upstream := &masterDelegationServer{}
    s := newMasterDelegationServer(t, upstream)

    rec := postChat868(s, `{"model":"served-model","messages":[{"role":"user","content":"hi"}],"stream":false}`)

    if rec.Code != http.StatusOK {
        t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
    }
    if got := upstream.hits.Load(); got != 1 {
        t.Fatalf("expected exactly 1 master hit, got %d", got)
    }
    if p, _ := upstream.lastPath.Load().(string); p != "/v1/chat/completions" {
        t.Fatalf("master path = %q, want /v1/chat/completions", p)
    }
    if !strings.Contains(rec.Body.String(), "from-master") {
        t.Fatalf("master response not passed through: %s", rec.Body.String())
    }
}

// #868: unsupported OpenAI fields must be explicitly rejected (400) before
// dispatch — the master contract rejects unknown fields, never silently drops
// them.
func Test868_MasterDelegation_UnsupportedFieldRejected(t *testing.T) {
    upstream := &masterDelegationServer{}
    s := newMasterDelegationServer(t, upstream)

    rec := postChat868(s, `{"model":"served-model","messages":[{"role":"user","content":"hi"}],"stream":false,"frequency_penalty":0.5}`)

    if rec.Code != http.StatusBadRequest {
        t.Fatalf("expected 400, got %d: %s", rec.Code, rec.Body.String())
    }
    if !strings.Contains(rec.Body.String(), "unsupported_chat_fields") {
        t.Fatalf("expected unsupported_chat_fields error type, got: %s", rec.Body.String())
    }
    if got := upstream.hits.Load(); got != 0 {
        t.Fatalf("master must not be dispatched, got %d hits", got)
    }
}

// #868: one generation attempt only — a master failure must not be replayed
// through RetryChat or a master-pool failover.
func Test868_MasterDelegation_SingleAttempt(t *testing.T) {
    upstream := &masterDelegationServer{status: http.StatusInternalServerError}
    s := newMasterDelegationServer(t, upstream)

    rec := postChat868(s, `{"model":"served-model","messages":[{"role":"user","content":"hi"}],"stream":false}`)

    if rec.Code == http.StatusOK {
        t.Fatalf("expected error status, got 200: %s", rec.Body.String())
    }
    if got := upstream.hits.Load(); got != 1 {
        t.Fatalf("generation must be attempted exactly once, got %d hits", got)
    }
}

// #868: the delegated body must carry the contract-v1 shape — no top-level
// top_p (travels inside extra), stream honored, tenant headers stamped.
func Test868_MasterDelegation_BodyContract(t *testing.T) {
    upstream := &masterDelegationServer{}
    s := newMasterDelegationServer(t, upstream)

    postChat868(s, `{"model":"served-model","messages":[{"role":"user","content":"hi"}],"stream":false,"top_p":0.9,"max_tokens":64}`)

    raw, _ := upstream.lastBody.Load().(string)
    var sent map[string]any
    if err := json.Unmarshal([]byte(raw), &sent); err != nil {
        t.Fatalf("master body not json: %v", err)
    }
    if _, ok := sent["top_p"]; ok {
        t.Fatalf("top_p must travel inside extra, got top-level key")
    }
    extra, _ := sent["extra"].(map[string]any)
    if extra["top_p"] != 0.9 {
        t.Fatalf("extra.top_p = %v, want 0.9", extra["top_p"])
    }
    if sent["max_tokens"] != float64(64) {
        t.Fatalf("max_tokens = %v, want 64", sent["max_tokens"])
    }
}

var _ = cluster.NodeStatus{} // keep cluster import if mocks move
var _ = adapter.ChatRequest{}
