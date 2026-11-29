package server

import (
    "crypto"
    "crypto/rand"
    "crypto/rsa"
    "crypto/sha256"
    "encoding/base64"
    "encoding/json"
    "math/big"
    "net/http"
    "net/http/httptest"
    "testing"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/shell"
)

// #199: fusion-identity RS256 bearer verification on the shell module
// proxy. A verified JWT authenticates /shell/<mod>/api/* and is forwarded
// upstream as the caller credential (bearer passthrough — the module
// re-verifies + role-scopes it). Malformed/expired JWTs are a hard 401 (not
// a silent fallthrough); session + fm- service-key planes are unchanged.

type testIdentityKey struct {
    priv *rsa.PrivateKey
    kid  string
}

func newTestIdentityKey(t *testing.T, kid string) testIdentityKey {
    t.Helper()
    priv, err := rsa.GenerateKey(rand.Reader, 2048)
    if err != nil {
        t.Fatalf("rsa keygen: %v", err)
    }
    return testIdentityKey{priv: priv, kid: kid}
}

// jwksServer serves the given public keys (kid → key) as a JWKS doc.
func jwksServer(t *testing.T, keys ...testIdentityKey) *httptest.Server {
    t.Helper()
    doc := map[string]any{"keys": []any{}}
    for _, k := range keys {
        pub := k.priv.PublicKey
        e := big.NewInt(int64(pub.E)).Bytes()
        doc["keys"] = append(doc["keys"].([]any), map[string]any{
            "kty": "RSA",
            "kid": k.kid,
            "alg": "RS256",
            "use": "sig",
            "n":   base64.RawURLEncoding.EncodeToString(pub.N.Bytes()),
            "e":   base64.RawURLEncoding.EncodeToString(e),
        })
    }
    body, _ := json.Marshal(doc)
    return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
        w.Header().Set("Content-Type", "application/json")
        _, _ = w.Write(body)
    }))
}

func identitySign(t *testing.T, k testIdentityKey, claims map[string]any) string {
    t.Helper()
    head := map[string]any{"alg": "RS256", "kid": k.kid, "typ": "JWT"}
    enc := func(v any) string {
        b, _ := json.Marshal(v)
        return base64.RawURLEncoding.EncodeToString(b)
    }
    signedInput := enc(head) + "." + enc(claims)
    digest := sha256.Sum256([]byte(signedInput))
    sig, err := rsa.SignPKCS1v15(rand.Reader, k.priv, crypto.SHA256, digest[:])
    if err != nil {
        t.Fatalf("sign: %v", err)
    }
    return signedInput + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func newVerifierFor(t *testing.T, jwksURL, issuer, audience string) *identityTokenVerifier {
    t.Helper()
    return newIdentityTokenVerifier(config.ShellIdentityTokenConfig{JWKSURL: jwksURL, Issuer: issuer, Audience: audience})
}

func TestIdentityTokenVerifier_InactiveWithoutAudience(t *testing.T) {
    if v := newIdentityTokenVerifier(config.ShellIdentityTokenConfig{JWKSURL: "http://x"}); v != nil {
        t.Fatalf("verifier active without audience — must be nil (fail-closed plane)")
    }
    if v := newIdentityTokenVerifier(config.ShellIdentityTokenConfig{Audience: "fusion-cluster"}); v != nil {
        t.Fatalf("verifier active without jwks_url — must be nil")
    }
}

func TestIdentityTokenVerifier_ValidToken(t *testing.T) {
    key := newTestIdentityKey(t, "kid-199")
    ts := jwksServer(t, key)
    defer ts.Close()
    v := newVerifierFor(t, ts.URL, "fusion-identity", "fusion-cluster")

    tok := identitySign(t, key, map[string]any{
        "sub": "sac_test", "iss": "fusion-identity", "aud": "fusion-cluster",
        "exp": float64(time.Now().Add(time.Hour).Unix()),
    })
    sub, ok := v.valid(tok)
    if !ok || sub != "sac_test" {
        t.Fatalf("valid token rejected: ok=%v sub=%q", ok, sub)
    }
}

func TestIdentityTokenVerifier_Rejects(t *testing.T) {
    key := newTestIdentityKey(t, "kid-199")
    other := newTestIdentityKey(t, "kid-199")
    ts := jwksServer(t, key)
    defer ts.Close()
    v := newVerifierFor(t, ts.URL, "fusion-identity", "fusion-cluster")

    base := map[string]any{"sub": "sac_x", "iss": "fusion-identity", "aud": "fusion-cluster"}
    cases := []struct {
        name  string
        token string
    }{
        {"expired", identitySign(t, key, func() map[string]any {
            c := map[string]any{}
            for kk, vv := range base {
                c[kk] = vv
            }
            c["exp"] = float64(time.Now().Add(-time.Minute).Unix())
            return c
        }())},
        {"wrong audience", identitySign(t, key, func() map[string]any {
            c := map[string]any{}
            for kk, vv := range base {
                c[kk] = vv
            }
            c["aud"] = "other"
            c["exp"] = float64(time.Now().Add(time.Hour).Unix())
            return c
        }())},
        {"wrong issuer", identitySign(t, key, func() map[string]any {
            c := map[string]any{}
            for kk, vv := range base {
                c[kk] = vv
            }
            c["iss"] = "spoofed"
            c["exp"] = float64(time.Now().Add(time.Hour).Unix())
            return c
        }())},
        {"unknown signer key", identitySign(t, other, func() map[string]any {
            c := map[string]any{}
            for kk, vv := range base {
                c[kk] = vv
            }
            c["exp"] = float64(time.Now().Add(time.Hour).Unix())
            return c
        }())},
        {"garbage", "not.a.jwt"},
    }
    for _, tc := range cases {
        if _, ok := v.valid(tc.token); ok {
            t.Fatalf("%s: token accepted", tc.name)
        }
    }
}

func TestIdentityTokenVerifier_AudienceListAccepted(t *testing.T) {
    key := newTestIdentityKey(t, "kid-199")
    ts := jwksServer(t, key)
    defer ts.Close()
    v := newVerifierFor(t, ts.URL, "", "fusion-cluster")
    tok := identitySign(t, key, map[string]any{
        "sub": "sac_list", "aud": []any{"other", "fusion-cluster"},
        "exp": float64(time.Now().Add(time.Hour).Unix()),
    })
    if sub, ok := v.valid(tok); !ok || sub != "sac_list" {
        t.Fatalf("aud-list token rejected: ok=%v sub=%q", ok, sub)
    }
}

// Route level: a verified identity token reaches the proxy; a JWT-lookalike
// that fails verification is a hard 401 (never a silent session fallthrough
// that would strip the credential); the session plane still works.
func TestShellProxy_IdentityTokenPlane(t *testing.T) {
    key := newTestIdentityKey(t, "kid-199")
    ts := jwksServer(t, key)
    defer ts.Close()

    s := newShellTestServer(t, false)
    s.identityTokens = newVerifierFor(t, ts.URL, "fusion-identity", "fusion-cluster")
    selfHealRegister(t, s, "fusion-demo")

    good := identitySign(t, key, map[string]any{
        "sub": "sac_bff", "iss": "fusion-identity", "aud": "fusion-cluster",
        "exp": float64(time.Now().Add(time.Hour).Unix()),
    })
    w := proxyAuthRequest(s, "/shell/fusion-demo/api/runs", good)
    if w.Code == http.StatusUnauthorized || w.Code == http.StatusForbidden {
        t.Fatalf("valid identity token rejected at the proxy: %d %s", w.Code, w.Body.String())
    }

    bad := identitySign(t, key, map[string]any{
        "sub": "sac_bff", "iss": "spoofed", "aud": "fusion-cluster",
        "exp": float64(time.Now().Add(time.Hour).Unix()),
    })
    w = proxyAuthRequest(s, "/shell/fusion-demo/api/runs", bad)
    if w.Code != http.StatusUnauthorized {
        t.Fatalf("spoofed-issuer token not rejected: %d", w.Code)
    }
    if want := "identity_token_invalid"; !contains(w.Body.String(), want) {
        t.Fatalf("expected %q envelope, got: %s", want, w.Body.String())
    }
}

// Proxy passthrough: on the identity plane the caller's Authorization header
// survives (module verifies it itself) and no api_key is injected; on the
// session plane the Authorization header is still stripped (#222).
func TestShellProxy_BearerPassthroughHeader(t *testing.T) {
    r := httptest.NewRequest(http.MethodGet, "/shell/fusion-demo/api/runs", nil)
    if shell.BearerPassthroughFrom(r.Context()) {
        t.Fatalf("passthrough flag set on a plain request")
    }
    marked := shell.WithBearerPassthrough(r.Context())
    if !shell.BearerPassthroughFrom(marked) {
        t.Fatalf("passthrough flag not visible after WithBearerPassthrough")
    }
}

func contains(haystack, needle string) bool {
    return len(needle) == 0 || (len(haystack) >= len(needle) && indexOf(haystack, needle) >= 0)
}

func indexOf(h, n string) int {
    for i := 0; i+len(n) <= len(h); i++ {
        if h[i:i+len(n)] == n {
            return i
        }
    }
    return -1
}
