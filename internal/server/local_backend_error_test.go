package server

import (
    "encoding/json"
    "net/http/httptest"
    "os"
    "strings"
    "testing"
)

// #759: the 503 body must carry node identity + the proxy hint so a
// proxy-routed cross-node delivery is self-diagnosing.
func Test759_LocalBackendUnavailableBody(t *testing.T) {
    body := localBackendUnavailableBody()
    host, err := os.Hostname()
    if err != nil || host == "" {
        host = "unknown"
    }
    if !strings.Contains(body, host) {
        t.Fatalf("body missing hostname %q: %s", host, body)
    }
    if !strings.Contains(body, "NO_PROXY=127.0.0.1,localhost") {
        t.Fatalf("body missing proxy hint: %s", body)
    }
    var parsed struct {
        Error struct {
            Message string `json:"message"`
            Type    string `json:"type"`
        } `json:"error"`
    }
    if err := json.Unmarshal([]byte(body), &parsed); err != nil {
        t.Fatalf("body is not valid JSON: %v", err)
    }
    if parsed.Error.Type != "server_error" {
        t.Fatalf("unexpected error type: %q", parsed.Error.Type)
    }
    if !strings.Contains(parsed.Error.Message, "Local backend not available") {
        t.Fatalf("unexpected message: %q", parsed.Error.Message)
    }
}

func Test759_WarnLocalBackendUnavailable(t *testing.T) {
    r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
    r.RemoteAddr = "10.0.0.9:51000"
    warnLocalBackendUnavailable(r, "Qwen3-32B-4bit")
}
