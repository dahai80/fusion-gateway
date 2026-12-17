package server

// Issue #862 review: the native /v1/messages upstream error path used
// http.Error, which forces Content-Type: text/plain even when the body is a
// valid JSON Anthropic error envelope. The bridge path (anthropic_openai_bridge
// .Finalize) already writes application/json with status preserved and
// x-request-id forwarded; the native path must match that contract so
// fusion-code's error bridge (isApiErrorLike) and SDK clients see the same
// shape regardless of which internal path produced the error.

import (
    "context"
    "net/http"
    "net/http/httptest"
    "strings"
    "testing"

    "github.com/fusion-gateway/fusion-gateway/internal/adapter"
    "github.com/fusion-gateway/fusion-gateway/internal/middleware"
)

// TestWriteMessagesError_NativeUpstreamPreservesJSONContentType: a native
// (non-bridge) *adapter.MessagesHTTPError from a bedrock/vertex/foundry
// provider must surface to the client with the upstream status code, the
// verbatim upstream JSON body, Content-Type: application/json, and the
// upstream x-request-id forwarded. Pre-fix http.Error downgraded the
// Content-Type to text/plain; charset=utf-8 and appended a trailing newline
// to the body, breaking the contract that the bridge path (#862) already
// honors. This test is the regression guard for that asymmetry.
func TestWriteMessagesError_NativeUpstreamPreservesJSONContentType(t *testing.T) {
    s := newTestServer()

    upstreamBody := `{"error":{"message":"rate limited, slow down","type":"rate_limit_error"}}`
    httpErr := &adapter.MessagesHTTPError{
        StatusCode: http.StatusTooManyRequests,
        RequestID:  "req_upstream_abc123",
        Body:       upstreamBody,
    }

    base := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
    entry := middleware.InitRequestLog(base)
    ctx := middleware.WithRequestLogContext(base, entry).Context()

    req := &adapter.AnthropicRequest{Model: "claude-sonnet-4-5"}
    rec := httptest.NewRecorder()
    s.writeMessagesError(ctx, rec, req, httpErr)

    if rec.Code != http.StatusTooManyRequests {
        t.Fatalf("status = %d, want %d (upstream status must be preserved)", rec.Code, http.StatusTooManyRequests)
    }
    gotBody := rec.Body.String()
    if gotBody != upstreamBody {
        t.Fatalf("body = %q, want verbatim upstream body %q (http.Error appends a newline; we must not)", gotBody, upstreamBody)
    }
    gotCT := rec.Header().Get("Content-Type")
    if !strings.HasPrefix(gotCT, "application/json") {
        t.Fatalf("Content-Type = %q, want application/json (http.Error forces text/plain; the bridge path uses application/json)", gotCT)
    }
    gotRID := rec.Header().Get("x-request-id")
    if gotRID != "req_upstream_abc123" {
        t.Fatalf("x-request-id = %q, want %q (upstream request-id must be forwarded)", gotRID, "req_upstream_abc123")
    }
}

// TestWriteMessagesError_NativeUpstreamEmptyBodyStillJSON: a
// *adapter.MessagesHTTPError with an empty Body (e.g. a 503 with no payload)
// falls back to a synthesized Anthropic error envelope. Even on the
// synthesized path the Content-Type must remain application/json.
func TestWriteMessagesError_NativeUpstreamEmptyBodyStillJSON(t *testing.T) {
    s := newTestServer()

    httpErr := &adapter.MessagesHTTPError{
        StatusCode: http.StatusServiceUnavailable,
        RequestID:  "",
        Body:       "",
    }

    base := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
    entry := middleware.InitRequestLog(base)
    ctx := middleware.WithRequestLogContext(base, entry).Context()

    req := &adapter.AnthropicRequest{Model: "claude-sonnet-4-5"}
    rec := httptest.NewRecorder()
    s.writeMessagesError(ctx, rec, req, httpErr)

    if rec.Code != http.StatusServiceUnavailable {
        t.Fatalf("status = %d, want %d", rec.Code, http.StatusServiceUnavailable)
    }
    gotCT := rec.Header().Get("Content-Type")
    if !strings.HasPrefix(gotCT, "application/json") {
        t.Fatalf("Content-Type = %q, want application/json", gotCT)
    }
    body := rec.Body.String()
    if !strings.Contains(body, `"type":"api_error"`) {
        t.Fatalf("synthesized body must carry the Anthropic error envelope, got %q", body)
    }
}

// TestWriteMessagesError_NonMessagesHTTPErrorStillJSON: a plain error (the
// fallback 502 path) must also surface as application/json. Even though
// pre-fix this always wrote text/plain, the JSON body it produces must be
// parseable by clients, matching the bridge contract.
func TestWriteMessagesError_NonMessagesHTTPErrorStillJSON(t *testing.T) {
    s := newTestServer()

    base := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
    entry := middleware.InitRequestLog(base)
    ctx := middleware.WithRequestLogContext(base, entry).Context()

    req := &adapter.AnthropicRequest{Model: "claude-sonnet-4-5"}
    rec := httptest.NewRecorder()
    s.writeMessagesError(ctx, rec, req, context.DeadlineExceeded)

    if rec.Code != http.StatusBadGateway {
        t.Fatalf("status = %d, want %d (fallback 502)", rec.Code, http.StatusBadGateway)
    }
    gotCT := rec.Header().Get("Content-Type")
    if !strings.HasPrefix(gotCT, "application/json") {
        t.Fatalf("Content-Type = %q, want application/json", gotCT)
    }
    body := rec.Body.String()
    if !strings.Contains(body, `"type":"api_error"`) {
        t.Fatalf("fallback body must carry the Anthropic error envelope, got %q", body)
    }
}
