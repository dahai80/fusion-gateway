package server

// fusion-site#215: feedback ingest handler contract. The store write path
// (PG insert) is covered by the fusion-ops report test + prod DDL; here we
// pin the HTTP contract: auth gate, validation, and the 503 when unwired.

import (
    "net/http"
    "net/http/httptest"
    "strings"
    "testing"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
)

func newFeedbackTestServer(t *testing.T) *Server {
    t.Helper()
    cfg := &config.ConfigSnapshot{Config: config.DefaultConfig()}
    cfg.Config.Shell.AdminKey = "test-admin-key-48-chars-aaaaaaaaaaaaaaaaaaaa"
    return &Server{cfg: cfg}
}

func postFeedback(s *Server, key string, body string) *httptest.ResponseRecorder {
    req := httptest.NewRequest(http.MethodPost, "/api/feedback", strings.NewReader(body))
    if key != "" {
        req.Header.Set("Authorization", "Bearer "+key)
    }
    rec := httptest.NewRecorder()
    s.handleFeedback(rec, req)
    return rec
}

func TestFeedbackRejectsBadCredential(t *testing.T) {
    s := newFeedbackTestServer(t)
    rec := postFeedback(s, "wrong-key", `{"type":"bug","description":"x"}`)
    if rec.Code != http.StatusUnauthorized {
        t.Fatalf("code = %d, want 401", rec.Code)
    }
}

func TestFeedbackValidatesTypeAndDescription(t *testing.T) {
    s := newFeedbackTestServer(t)
    s.SetFeedbackStore(NewFeedbackStore("")) // store set but DSN empty: never reached before 400
    key := "test-admin-key-48-chars-aaaaaaaaaaaaaaaaaaaa"
    if rec := postFeedback(s, key, `{"type":"spam","description":"x"}`); rec.Code != http.StatusBadRequest {
        t.Fatalf("bad type: code = %d, want 400", rec.Code)
    }
    if rec := postFeedback(s, key, `{"type":"bug","description":""}`); rec.Code != http.StatusBadRequest {
        t.Fatalf("empty description: code = %d, want 400", rec.Code)
    }
    if rec := postFeedback(s, key, `{"type":"bug"}`); rec.Code != http.StatusBadRequest {
        t.Fatalf("missing description: code = %d, want 400", rec.Code)
    }
    long := strings.Repeat("a", 2001)
    if rec := postFeedback(s, key, `{"type":"bug","description":"`+long+`"}`); rec.Code != http.StatusBadRequest {
        t.Fatalf("overlong description: code = %d, want 400", rec.Code)
    }
}

func TestFeedbackUnwiredStoreIs503(t *testing.T) {
    s := newFeedbackTestServer(t)
    rec := postFeedback(s, "test-admin-key-48-chars-aaaaaaaaaaaaaaaaaaaa", `{"type":"bug","description":"x"}`)
    if rec.Code != http.StatusServiceUnavailable {
        t.Fatalf("code = %d, want 503", rec.Code)
    }
}

func TestFeedbackMethodGate(t *testing.T) {
    s := newFeedbackTestServer(t)
    req := httptest.NewRequest(http.MethodGet, "/api/feedback", nil)
    rec := httptest.NewRecorder()
    s.handleFeedback(rec, req)
    if rec.Code != http.StatusMethodNotAllowed {
        t.Fatalf("code = %d, want 405", rec.Code)
    }
}
