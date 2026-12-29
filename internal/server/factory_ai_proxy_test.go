package server

// factory_ai_proxy_test.go — #949 settlement P7 consumer leg: the
// factory-ai loopback TCP control plane (JSON-RPC 2.0 over POST, plus the
// stage REST surface) is reachable through the gateway at /factory-ai/*
// instead of direct-dialing 127.0.0.1:11519. Loopback-only stays a
// daemon-side invariant; the gateway refuses a non-loopback base_url.

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/fusion-gateway/fusion-gateway/internal/config"
)

// factoryAIUpstream stands in for the factory-ai daemon control plane: it
// records the hit path and body and answers a JSON-RPC result.
func factoryAIUpstream(t *testing.T) (*httptest.Server, *[]string, *[]string) {
	t.Helper()
	pathSeen, bodySeen := &[]string{}, &[]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*pathSeen = append(*pathSeen, r.URL.Path)
		buf := make([]byte, 4096)
		n, _ := r.Body.Read(buf)
		*bodySeen = append(*bodySeen, string(buf[:n]))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"ok":true}}`))
	}))
	return srv, pathSeen, bodySeen
}

// Test949_RouteDisabledWhenUnset: no factory_ai.base_url — no routes
// registered (the model-hub disable-able pattern; unset = absent).
func Test949_RouteDisabledWhenUnset(t *testing.T) {
	s := newTestServer()
	mux := http.NewServeMux()
	s.registerFactoryAIProxy(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/factory-ai/", strings.NewReader(`{}`)))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unset factory_ai must leave the route unregistered, got status %d", rec.Code)
	}
}

// Test949_NonLoopbackBaseURLRefused: a non-loopback base_url registers no
// route (defense in depth behind config.Validate) — loopback-only is the
// daemon's invariant and the gateway must not become the bypass.
func Test949_NonLoopbackBaseURLRefused(t *testing.T) {
	s := newTestServer()
	s.cfg.Config.FactoryAI = config.FactoryAIConfig{BaseURL: "http://10.1.2.3:11519"}
	mux := http.NewServeMux()
	s.registerFactoryAIProxy(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/factory-ai/", strings.NewReader(`{}`)))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("non-loopback factory_ai.base_url must be refused (no route), got status %d", rec.Code)
	}
}

// Test949_JSONRPCPostPassthrough: POST /factory-ai/<path> strips the mount
// prefix and relays the JSON-RPC body and the upstream result both ways.
func Test949_JSONRPCPostPassthrough(t *testing.T) {
	srv, pathSeen, bodySeen := factoryAIUpstream(t)
	defer srv.Close()
	s := newTestServer()
	s.cfg.Config.FactoryAI = config.FactoryAIConfig{BaseURL: srv.URL}
	mux := http.NewServeMux()
	s.registerFactoryAIProxy(mux)

	body := `{"jsonrpc":"2.0","id":7,"method":"task.status","params":{"id":"t1"}}`
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/factory-ai/rpc", strings.NewReader(body)))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body: %s", rec.Code, rec.Body.String())
	}
	if len(*pathSeen) != 1 || (*pathSeen)[0] != "/rpc" {
		t.Fatalf("upstream path = %v, want /rpc (mount prefix stripped)", *pathSeen)
	}
	if len(*bodySeen) != 1 || !strings.Contains((*bodySeen)[0], `"method":"task.status"`) {
		t.Fatalf("upstream body = %q, want verbatim JSON-RPC body", (*bodySeen)[0])
	}
	if !strings.Contains(rec.Body.String(), `"result"`) {
		t.Fatalf("expected upstream result relayed, got: %s", rec.Body.String())
	}
}

// Test949_StageRESTPassthrough: the stage REST surface (factory-ai PR #31,
// POST /v1/factory/stages/{stage}) reaches the same upstream paths.
func Test949_StageRESTPassthrough(t *testing.T) {
	srv, pathSeen, _ := factoryAIUpstream(t)
	defer srv.Close()
	s := newTestServer()
	s.cfg.Config.FactoryAI = config.FactoryAIConfig{BaseURL: srv.URL}
	mux := http.NewServeMux()
	s.registerFactoryAIProxy(mux)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/factory-ai/v1/factory/stages/build", strings.NewReader(`{}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if len(*pathSeen) != 1 || (*pathSeen)[0] != "/v1/factory/stages/build" {
		t.Fatalf("upstream path = %v, want /v1/factory/stages/build", *pathSeen)
	}
}
