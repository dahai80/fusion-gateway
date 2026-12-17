package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// dispatchArtifacts runs the registered chain (withShellSession →
// requireShellAdmin → handleArtifactsRpc) exactly as muxed in shell.go.
func dispatchArtifacts(s *Server, token, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/artifacts", strings.NewReader(body))
	req.Header.Set("X-Tenant-Id", "tenant-forged")
	req.Header.Set("X-Fusion-Tenant-ID", "tenant-forged")
	req.Header.Set("X-Fusion-Tenant", "tenant-forged")
	req.Header.Set("X-Fusion-Trace", "trace-artifacts")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	s.withShellSession(requireShellAdmin(s.handleArtifactsRpc))(w, req)
	return w
}

func TestArtifactsProxy_StampsIdentityAndForwards(t *testing.T) {
	var captured http.Header
	var capturedBody []byte
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		captured = r.Header.Clone()
		b, _ := io.ReadAll(r.Body)
		capturedBody = b
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"artifacts":[]}}`))
	}))
	defer upstream.Close()

	t.Setenv("FUSION_ARTIFACTS_URL", upstream.URL)
	t.Setenv("FUSION_ARTIFACTS_API_KEY", "test-engine-key")

	s := newShellTestServer(t, false)
	_, login := loginShell(t, s, "admin", "s3cret")
	token := login["token"].(string)

	w := dispatchArtifacts(s, token, `{"jsonrpc":"2.0","id":1,"method":"artifact.list_all","params":{"caller_user_id":"spoofed","page":1}}`)
	if w.Code != http.StatusOK {
		t.Fatalf("proxy code = %d body=%s", w.Code, w.Body.String())
	}
	if got := captured.Get("X-API-Key"); got != "test-engine-key" {
		t.Fatalf("X-API-Key = %q, want engine key", got)
	}
	for _, header := range []string{"X-Tenant-Id", "X-Fusion-Tenant-ID", "X-Fusion-Tenant"} {
		if got := captured.Get(header); got != "local" {
			t.Errorf("%s = %q, want verified shell tenant local", header, got)
		}
	}
	if got := captured.Get("X-Fusion-Trace"); got != "trace-artifacts" {
		t.Errorf("X-Fusion-Trace = %q, want trace-artifacts", got)
	}
	var rpc struct {
		Params map[string]any `json:"params"`
		Method string         `json:"method"`
	}
	if err := json.Unmarshal(capturedBody, &rpc); err != nil {
		t.Fatalf("upstream body decode: %v", err)
	}
	if rpc.Method != "artifact.list_all" {
		t.Fatalf("method = %q", rpc.Method)
	}
	// client-sent spoofed caller must be overwritten from session claims
	if rpc.Params["caller_user_id"] != "admin" || rpc.Params["owner_user_id"] != "admin" {
		t.Fatalf("identity stamp failed: caller=%v owner=%v", rpc.Params["caller_user_id"], rpc.Params["owner_user_id"])
	}
	if w.Body.String() != `{"jsonrpc":"2.0","id":1,"result":{"artifacts":[]}}` {
		t.Fatalf("response not passed through: %s", w.Body.String())
	}
}

func TestArtifactsProxy_NonAdminAndAnonymousRejected(t *testing.T) {
	s := newShellTestServer(t, false)
	_, login := loginShell(t, s, "admin", "s3cret")
	adminToken := login["token"].(string)

	// non-admin shell user → 403 (tenant-wide engine listing stays admin-only)
	_ = shellRequest(t, s, adminToken, http.MethodPost, "/api/v1/shell/users",
		`{"username":"bob","display_name":"Bob","password":"bobpassword","permissions":[]}`)
	_, bobLogin := loginShell(t, s, "bob", "bobpassword")
	bobToken := bobLogin["token"].(string)
	if w := dispatchArtifacts(s, bobToken, `{"jsonrpc":"2.0","id":1,"method":"ping"}`); w.Code != http.StatusForbidden {
		t.Fatalf("non-admin code = %d, want 403", w.Code)
	}
	// anonymous → 401
	if w := dispatchArtifacts(s, "", `{"jsonrpc":"2.0","id":1,"method":"ping"}`); w.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous code = %d, want 401", w.Code)
	}
}

func TestArtifactsProxy_UpstreamUnreachable(t *testing.T) {
	t.Setenv("FUSION_ARTIFACTS_URL", "http://127.0.0.1:1") // dead port
	s := newShellTestServer(t, false)
	_, login := loginShell(t, s, "admin", "s3cret")
	token := login["token"].(string)
	w := dispatchArtifacts(s, token, `{"jsonrpc":"2.0","id":1,"method":"ping"}`)
	if w.Code != http.StatusBadGateway {
		t.Fatalf("code = %d, want 502", w.Code)
	}
}

// dispatchOfficeArtifacts runs the #743 office chain (withShellSession →
// handleArtifactsOfficeRpc) exactly as muxed in shell.go — no admin gate.
func dispatchOfficeArtifacts(s *Server, token, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/office/artifacts", strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	s.withShellSession(s.handleArtifactsOfficeRpc)(w, req)
	return w
}

func TestOfficeArtifacts_NonAdminOwnerScopedAllowed(t *testing.T) {
	var capturedBody []byte
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		capturedBody = b
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"artifact":{"id":"art-1"}}}`))
	}))
	defer upstream.Close()

	t.Setenv("FUSION_ARTIFACTS_URL", upstream.URL)
	t.Setenv("FUSION_ARTIFACTS_API_KEY", "test-engine-key")

	s := newShellTestServer(t, false)
	_, login := loginShell(t, s, "admin", "s3cret")
	adminToken := login["token"].(string)
	_ = shellRequest(t, s, adminToken, http.MethodPost, "/api/v1/shell/users",
		`{"username":"bob","display_name":"Bob","password":"bobpassword","permissions":[]}`)
	_, bobLogin := loginShell(t, s, "bob", "bobpassword")
	bobToken := bobLogin["token"].(string)

	// a regular user may call owner-scoped methods; identity is stamped
	// from the session, not the body
	w := dispatchOfficeArtifacts(s, bobToken, `{"jsonrpc":"2.0","id":1,"method":"artifact.create","params":{"caller_user_id":"spoofed","name":"x"}}`)
	if w.Code != http.StatusOK {
		t.Fatalf("owner-scoped create code = %d body=%s", w.Code, w.Body.String())
	}
	var rpc struct {
		Params map[string]any `json:"params"`
		Method string         `json:"method"`
	}
	if err := json.Unmarshal(capturedBody, &rpc); err != nil {
		t.Fatalf("upstream body decode: %v", err)
	}
	if rpc.Params["caller_user_id"] != "bob" || rpc.Params["owner_user_id"] != "bob" {
		t.Fatalf("identity stamp failed: caller=%v owner=%v", rpc.Params["caller_user_id"], rpc.Params["owner_user_id"])
	}

	// tenant-wide listings stay off the office plane
	if w := dispatchOfficeArtifacts(s, bobToken, `{"jsonrpc":"2.0","id":1,"method":"artifact.list_all"}`); w.Code != http.StatusForbidden {
		t.Fatalf("list_all on office plane code = %d, want 403", w.Code)
	}
	if w := dispatchOfficeArtifacts(s, bobToken, `{"jsonrpc":"2.0","id":1,"method":"artifact.list_recycle"}`); w.Code != http.StatusForbidden {
		t.Fatalf("list_recycle on office plane code = %d, want 403", w.Code)
	}
	// #748: session-scoped artifact.list is allowlisted for the office
	// plane (fusion-office#77 reconciliation sweep)
	wList := dispatchOfficeArtifacts(s, bobToken, `{"jsonrpc":"2.0","id":1,"method":"artifact.list","params":{"session_id":"bob-sweep"}}`)
	if wList.Code != http.StatusOK {
		t.Fatalf("list on office plane code = %d body=%s", wList.Code, wList.Body.String())
	}
	// anonymous rejected like the admin plane
	if w := dispatchOfficeArtifacts(s, "", `{"jsonrpc":"2.0","id":1,"method":"artifact.create"}`); w.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous code = %d, want 401", w.Code)
	}
	// admin plane still accepts list_all from an admin
	if w := dispatchArtifacts(s, adminToken, `{"jsonrpc":"2.0","id":1,"method":"artifact.list_all"}`); w.Code != http.StatusOK {
		t.Fatalf("admin list_all code = %d body=%s", w.Code, w.Body.String())
	}
}

// Issue #815 (fusion-site#237): GET /api/v1/office/artifacts used to fall
// through to the SPA catch-all 404 ("no route for GET ...") while the POST
// sibling worked. The GET now translates to the owner-scoped artifact.list
// JSON-RPC method, authenticated and stamped like the POST sibling.
func Test815_OfficeArtifactsGETList(t *testing.T) {
	var capturedBody []byte
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		capturedBody = b
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":"office-artifacts-list","result":{"artifacts":[{"id":"art-1"}]}}`))
	}))
	defer upstream.Close()

	t.Setenv("FUSION_ARTIFACTS_URL", upstream.URL)
	t.Setenv("FUSION_ARTIFACTS_API_KEY", "test-engine-key")

	s := newShellTestServer(t, false)
	_, login := loginShell(t, s, "admin", "s3cret")
	token := login["token"].(string)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/office/artifacts?source=office&caller_user_id=spoofed", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	s.withShellSession(s.handleArtifactsOfficeList)(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GET list code = %d body=%s", w.Code, w.Body.String())
	}
	var rpc struct {
		Method string         `json:"method"`
		Params map[string]any `json:"params"`
	}
	if err := json.Unmarshal(capturedBody, &rpc); err != nil {
		t.Fatalf("upstream body decode: %v", err)
	}
	if rpc.Method != "artifact.list" {
		t.Fatalf("GET must translate to artifact.list, got %q", rpc.Method)
	}
	if rpc.Params["caller_user_id"] != "admin" || rpc.Params["owner_user_id"] != "admin" {
		t.Fatalf("identity stamp failed: caller=%v owner=%v", rpc.Params["caller_user_id"], rpc.Params["owner_user_id"])
	}
	if rpc.Params["source"] != "office" {
		t.Fatalf("query params must merge into the request params, got %v", rpc.Params["source"])
	}
	if rpc.Params["caller_user_id"] == "spoofed" {
		t.Fatal("client-sent caller_user_id must be overwritten from session claims")
	}
	// the engine response is returned verbatim
	if !strings.Contains(w.Body.String(), `"art-1"`) {
		t.Fatalf("engine JSON-RPC response must pass through, got %s", w.Body.String())
	}
}
