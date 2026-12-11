package server

// Issue #816 (fusion-site#239): the visual login captcha has no automation
// path, so unattended CI-level E2E cannot establish an authenticated
// session. The bypass is strictly env-gated (FUSION_E2E_BYPASS_TOKEN,
// optional FUSION_E2E_BYPASS_CIDR), constant-time compared, skips ONLY the
// captcha gate — the identity upstream still performs the full credential
// check — and the token is stripped before the body is forwarded upstream.

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func portal816(t *testing.T, upstream *url.URL) *authPortal {
	t.Helper()
	s := newShellTestServer(t, false)
	s.cfg.Config.Shell.Captcha.Enabled = true
	p := &authPortal{
		identity:      upstream,
		httpClient:    newIdentityHTTPClient(),
		loginThrottle: newShellLoginThrottle(),
		captcha:       s.shellCaptcha,
	}
	return p
}

func portal816Login(p *authPortal, body map[string]string) *httptest.ResponseRecorder {
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, "/auth/api/identity/api/v1/auth/login", strings.NewReader(string(raw)))
	w := httptest.NewRecorder()
	p.handlePortalLogin(w, req, "/api/v1/auth/login")
	return w
}

// env unset -> the bypass is a hard no: missing captcha is still rejected.
func Test816_E2EBypassDisabledByDefault(t *testing.T) {
	reached := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached = true
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	p := portal816(t, u)
	w := portal816Login(p, map[string]string{
		"username": "admin", "password": "x",
		"e2e_bypass_token": "whatever",
	})
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "captcha_missing") {
		t.Fatalf("env unset must keep the captcha gate, got %d %s", w.Code, w.Body.String())
	}
	if reached {
		t.Fatal("captcha failure must not reach identity")
	}
}

// env set + matching token -> captcha skipped, credentials still checked
// upstream, and the bypass token is stripped from the forwarded body.
func Test816_E2EBypassSkipsCaptchaOnly(t *testing.T) {
	var upstreamBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	p := portal816(t, u)
	t.Setenv("FUSION_E2E_BYPASS_TOKEN", "e2e-secret-token-816")
	w := portal816Login(p, map[string]string{
		"username": "e2e-bot", "password": "real-test-credential",
		"e2e_bypass_token": "e2e-secret-token-816",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("matching bypass token must skip the captcha gate, got %d %s", w.Code, w.Body.String())
	}
	if strings.Contains(string(upstreamBody), "e2e-secret-token-816") {
		t.Fatal("bypass token must be stripped before forwarding upstream")
	}
	if !strings.Contains(string(upstreamBody), "real-test-credential") {
		t.Fatal("credentials must still be forwarded for the upstream credential check")
	}
}

// env set but wrong token -> no bypass, captcha gate applies.
func Test816_E2EBypassWrongTokenRejected(t *testing.T) {
	reached := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached = true
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	p := portal816(t, u)
	t.Setenv("FUSION_E2E_BYPASS_TOKEN", "e2e-secret-token-816")
	w := portal816Login(p, map[string]string{
		"username": "admin", "password": "x",
		"e2e_bypass_token": "wrong-token",
	})
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "captcha_missing") {
		t.Fatalf("wrong token must not bypass, got %d %s", w.Code, w.Body.String())
	}
	if reached {
		t.Fatal("failed bypass must not reach identity")
	}
}

// CIDR restriction: httptest.NewRequest defaults RemoteAddr to 192.0.2.1
// (TEST-NET-1) — an allowlist that excludes it blocks the bypass even with
// a matching token.
func Test816_E2EBypassCIDRRestricted(t *testing.T) {
	reached := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached = true
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	p := portal816(t, u)
	t.Setenv("FUSION_E2E_BYPASS_TOKEN", "e2e-secret-token-816")
	t.Setenv("FUSION_E2E_BYPASS_CIDR", "10.0.0.0/8,192.168.100.0/24")
	w := portal816Login(p, map[string]string{
		"username": "admin", "password": "x",
		"e2e_bypass_token": "e2e-secret-token-816",
	})
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "captcha_missing") {
		t.Fatalf("source outside the CIDR allowlist must not bypass, got %d %s", w.Code, w.Body.String())
	}
	if reached {
		t.Fatal("CIDR-blocked bypass must not reach identity")
	}
	// widen the allowlist to cover the test source -> bypass honored again
	t.Setenv("FUSION_E2E_BYPASS_CIDR", "192.0.2.0/24")
	w = portal816Login(p, map[string]string{
		"username": "e2e-bot", "password": "real-test-credential",
		"e2e_bypass_token": "e2e-secret-token-816",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("source inside the CIDR allowlist must bypass, got %d %s", w.Code, w.Body.String())
	}
}

func Test816_StripE2EBypassToken(t *testing.T) {
	body := []byte(`{"username":"a","password":"b","e2e_bypass_token":"t"}`)
	out := stripE2EBypassToken(body)
	if strings.Contains(string(out), "e2e_bypass_token") {
		t.Fatalf("token field must be removed, got %s", out)
	}
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatalf("stripped body must stay valid JSON: %v", err)
	}
	if m["username"] != "a" || m["password"] != "b" {
		t.Fatalf("other fields must survive: %s", out)
	}
	// absent field -> body returned as-is
	same := []byte(`{"username":"a"}`)
	if string(stripE2EBypassToken(same)) != string(same) {
		t.Fatalf("body without the field must be unchanged, got %s", stripE2EBypassToken(same))
	}
}
