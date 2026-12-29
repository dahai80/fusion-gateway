package adapter

import (
    "encoding/json"
    "fmt"
    "net/http"
    "net/http/httptest"
    "strings"
    "sync/atomic"
    "testing"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
)

func TestBranchBounds(t *testing.T) {
    id := strings.Repeat("λ", 128)
    for _, version := range []int64{0, 9223372036854775807} {
        raw := fmt.Sprintf(`{"id":%q,"version":%d,"end":false}`, id, version)
        var hint KVBranchHint
        if err := json.Unmarshal([]byte(raw), &hint); err != nil || hint.ID != id || hint.Version != version || hint.End {
            t.Fatalf("invalid boundary result for version %d: %v", version, err)
        }
    }
}

func TestBranchRedirect(t *testing.T) {
    var calls atomic.Int32
    target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        calls.Add(1)
        fmt.Fprint(w, `{"id":"redirected"}`)
    }))
    defer target.Close()
    for _, status := range []int{307, 308} {
        origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
            http.Redirect(w, r, target.URL, status)
        }))
        p := NewFusionMLXProvider(config.BackendConfig{BaseURL: origin.URL}, config.RoutingConfig{})
        hint := KVBranchHint{ID: "review", Version: 0}
        req := &ChatRequest{Model: "m", LocalKVBranch: &hint}
        calls.Store(0)
        if _, err := p.Chat(t.Context(), req); err == nil {
            t.Errorf("followed HTTP %d with local hint", status)
        }
        req.Stream = true
        if ch, err := p.StreamChat(t.Context(), req); err == nil {
            for range ch {
            }
            t.Errorf("followed HTTP %d on hinted stream", status)
        }
        if calls.Load() != 0 {
            t.Errorf("redirect target received %d hinted requests", calls.Load())
        }
        if _, err := p.Chat(t.Context(), &ChatRequest{Model: "m"}); err != nil {
            t.Errorf("ordinary redirect failed: %v", err)
        }
        origin.Close()
    }
}
