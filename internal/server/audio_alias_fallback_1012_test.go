package server

import (
    "context"
    "log/slog"
    "net/http"
    "net/http/httptest"
    "strings"
    "testing"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
)

// audioAliasMLXServer (#1012): fusion-mlx stand-in serving a models list
// WITHOUT the server-side alias ids ("kokoro", "openai/whisper-tiny" come
// from fusion-mlx's aliases.json and are not exposed over /v1/models), plus
// the two audio surfaces. The gateway router cannot resolve these ids to the
// local backend, so requests fall through to the cloud chain today.
func audioAliasMLXServer(t *testing.T) *httptest.Server {
    t.Helper()
    return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        switch r.URL.Path {
        case "/v1/models":
            w.Header().Set("Content-Type", "application/json")
            _, _ = w.Write([]byte(`{"object":"list","data":[{"id":"kokoro-82m","object":"model","owned_by":"mlx"},{"id":"whisper-tiny.en","object":"model","owned_by":"mlx"}]}`))
        case "/v1/audio/speech":
            w.Header().Set("Content-Type", "audio/wav")
            _, _ = w.Write([]byte("RIFF....WAVEfmt"))
        case "/v1/audio/transcriptions":
            w.Header().Set("Content-Type", "application/json")
            _, _ = w.Write([]byte(`{"text":"hello world"}`))
        default:
            w.WriteHeader(http.StatusNotFound)
        }
    }))
}

// audioAliasServer wires a gateway test server with a local fusion-mlx
// backend plus a cloud provider that lacks speech/transcription support
// (mirrors the production cloud_default fallback when no cloud provider
// implements those interfaces).
func audioAliasServer(t *testing.T, mlxURL string) *Server {
    t.Helper()
    s := newTestServer()
    registerLocalMLX(t, s, mlxURL)
    s.pool.Register("test-cloud", &mockProvider{name: "test-cloud", healthy: true}, config.BackendConfig{Type: "openai", Enabled: true})
    return s
}

// TestHandleSpeech_AliasFallsBackToLocal (#1012): model "kokoro" is a
// fusion-mlx server-side alias the router cannot resolve, so the decision
// lands on the cloud default whose provider has no Speech interface. The
// handler must fall back to the local fusion-mlx proxy instead of 400ing
// "Provider does not support speech".
func TestHandleSpeech_AliasFallsBackToLocal(t *testing.T) {
    srv := audioAliasMLXServer(t)
    defer srv.Close()
    s := audioAliasServer(t, srv.URL)

    body := `{"model":"kokoro","input":"Hello world","voice":"af_heart","response_format":"wav"}`
    req := httptest.NewRequest(http.MethodPost, "/v1/audio/speech", strings.NewReader(body))
    rec := httptest.NewRecorder()
    s.handleSpeech(rec, req)

    if rec.Code != http.StatusOK {
        t.Fatalf("status = %d, want 200, body: %s", rec.Code, rec.Body.String())
    }
    if ct := rec.Header().Get("Content-Type"); ct != "audio/wav" {
        t.Fatalf("content type = %q, want audio/wav", ct)
    }
    if got := rec.Body.String(); got != "RIFF....WAVEfmt" {
        t.Fatalf("body = %q, want proxied wav bytes", got)
    }
    slog.Info("TestHandleSpeech_AliasFallsBackToLocal passed")
}

// TestHandleTranscriptions_AliasFallsBackToLocal (#1012): same alias gap for
// /v1/audio/transcriptions with a multipart body — the raw multipart body
// must reach fusion-mlx verbatim even though ParseMultipartForm consumed it.
func TestHandleTranscriptions_AliasFallsBackToLocal(t *testing.T) {
    srv := audioAliasMLXServer(t)
    defer srv.Close()
    s := audioAliasServer(t, srv.URL)

    mp := "--FUSBOUND\r\nContent-Disposition: form-data; name=\"model\"\r\n\r\nopenai/whisper-tiny\r\n" +
        "--FUSBOUND\r\nContent-Disposition: form-data; name=\"file\"; filename=\"a.wav\"\r\nContent-Type: audio/wav\r\n\r\nRIFF\r\n" +
        "--FUSBOUND--\r\n"
    req := httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions", strings.NewReader(mp))
    req.Header.Set("Content-Type", "multipart/form-data; boundary=FUSBOUND")
    rec := httptest.NewRecorder()
    s.handleTranscriptions(rec, req)

    if rec.Code != http.StatusOK {
        t.Fatalf("status = %d, want 200, body: %s", rec.Code, rec.Body.String())
    }
    if got := rec.Body.String(); got != `{"text":"hello world"}` {
        t.Fatalf("body = %q, want proxied transcription JSON", got)
    }
    slog.Info("TestHandleTranscriptions_AliasFallsBackToLocal passed")
}

// TestHandleTranscriptions_LocalBackendDirect: a model the router resolves
// to the local backend takes the #366-style local proxy branch (the
// transcriptions handler previously had none at all).
func TestHandleTranscriptions_LocalBackendDirect(t *testing.T) {
    srv := audioAliasMLXServer(t)
    defer srv.Close()
    s := audioAliasServer(t, srv.URL)

    mp := "--FUSBOUND\r\nContent-Disposition: form-data; name=\"model\"\r\n\r\nkokoro-82m\r\n" +
        "--FUSBOUND\r\nContent-Disposition: form-data; name=\"file\"; filename=\"a.wav\"\r\nContent-Type: audio/wav\r\n\r\nRIFF\r\n" +
        "--FUSBOUND--\r\n"
    req := httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions", strings.NewReader(mp))
    req.Header.Set("Content-Type", "multipart/form-data; boundary=FUSBOUND")
    rec := httptest.NewRecorder()
    s.handleTranscriptions(rec, req)

    if rec.Code != http.StatusOK {
        t.Fatalf("status = %d, want 200, body: %s", rec.Code, rec.Body.String())
    }
    if got := rec.Body.String(); got != `{"text":"hello world"}` {
        t.Fatalf("body = %q, want proxied transcription JSON", got)
    }
    slog.Info("TestHandleTranscriptions_LocalBackendDirect passed")
}

// TestHandleSpeech_NoLocalBackendStillErrors (#1012): with no fusion-mlx
// backend configured the fallback degrades to 503 (backend unavailable),
// never a silent success.
func TestHandleSpeech_NoLocalBackendStillErrors(t *testing.T) {
    s := newTestServer()
    s.pool.Register("test-cloud", &mockProvider{name: "test-cloud", healthy: true}, config.BackendConfig{Type: "openai", Enabled: true})
    s.router.SetLocalReady(false)

    body := `{"model":"some-cloud-only-model","input":"Hello"}`
    req := httptest.NewRequest(http.MethodPost, "/v1/audio/speech", strings.NewReader(body))
    rec := httptest.NewRecorder()
    s.handleSpeech(rec, req)

    if rec.Code == http.StatusOK {
        t.Fatalf("status = 200, want error status, body: %s", rec.Body.String())
    }
    slog.Info("TestHandleSpeech_NoLocalBackendStillErrors passed", "status", rec.Code)
    _ = context.Background()
}
