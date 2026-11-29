package server

import (
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"log/slog"
	"math/big"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/fusion-gateway/fusion-gateway/internal/config"
)

// #199: fusion-identity RS256 token verification for the shell module-proxy
// plane. A Bearer JWT on /shell/<mod>/api/* is verified against identity's
// JWKS (kid lookup, RS256-only, issuer + audience checks) and then forwarded
// upstream as the caller credential — the module re-verifies the same token
// against its own JWKS and role-scopes it (cowork#655 contract). Inactive
// unless shell.identity_token.audience (and a resolvable jwks_url) exist —
// the session + module-service-key planes are unchanged.
//
// JWKS is fetched lazily on first verification and refreshed at most hourly
// (same cadence as the OIDC provider in internal/middleware/oidc.go).

const identityJWKSRefreshInterval = time.Hour

type identityTokenVerifier struct {
	jwksURL  string
	issuer   string
	audience string

	mu        sync.RWMutex
	keys      map[string]*rsa.PublicKey
	fetchedAt time.Time
}

func newIdentityTokenVerifier(cfg config.ShellIdentityTokenConfig) *identityTokenVerifier {
	jwksURL := strings.TrimSpace(cfg.JWKSURL)
	if v := strings.TrimSpace(os.Getenv("FUSION_SHELL_IDENTITY_JWKS_URL")); v != "" {
		jwksURL = v
	}
	issuer := strings.TrimSpace(cfg.Issuer)
	if v := strings.TrimSpace(os.Getenv("FUSION_SHELL_IDENTITY_ISSUER")); v != "" {
		issuer = v
	}
	audience := strings.TrimSpace(cfg.Audience)
	if v := strings.TrimSpace(os.Getenv("FUSION_SHELL_IDENTITY_AUDIENCE")); v != "" {
		audience = v
	}
	// Audience is required (see ShellIdentityTokenConfig doc) — without it a
	// token the gateway accepts could be rejected (or worse, over-accepted)
	// by the module-side verifier that does check aud.
	if jwksURL == "" || audience == "" {
		return nil
	}
	return &identityTokenVerifier{jwksURL: jwksURL, issuer: issuer, audience: audience}
}

// looksLikeIdentityJWT distinguishes a JWT bearer (three dot-separated
// segments, no whitespace) from shell session tokens and fm- module keys.
func looksLikeIdentityJWT(token string) bool {
	return token != "" && strings.Count(token, ".") == 2 && !strings.ContainsAny(token, " \t")
}

// valid verifies the token and returns its sub claim. Any failure → false
// (fail-closed; the caller falls through to the session plane).
func (v *identityTokenVerifier) valid(tokenStr string) (string, bool) {
	if v == nil {
		return "", false
	}
	claims, err := v.parse(tokenStr)
	if err != nil {
		slog.Info("shell proxy identity token rejected", "error", err)
		return "", false
	}
	sub, _ := claims["sub"].(string)
	return sub, true
}

func (v *identityTokenVerifier) parse(tokenStr string) (map[string]any, error) {
	segments := strings.Split(tokenStr, ".")
	var header struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	headerBytes, err := base64.RawURLEncoding.DecodeString(segments[0])
	if err != nil {
		return nil, fmt.Errorf("malformed header segment")
	}
	if err := json.Unmarshal(headerBytes, &header); err != nil {
		return nil, fmt.Errorf("malformed header json")
	}
	if header.Alg != "RS256" {
		return nil, fmt.Errorf("unexpected alg %q", header.Alg)
	}
	if header.Kid == "" {
		return nil, fmt.Errorf("missing kid")
	}
	pub := v.publicKey(header.Kid)
	if pub == nil {
		return nil, fmt.Errorf("unknown kid %q", header.Kid)
	}
	// Signature over the signed input (header.payload).
	var claims map[string]any
	if err := verifyRS256ClaimsigningInput(strings.Join(segments[:2], "."), segments[2], pub, &claims); err != nil {
		return nil, err
	}
	if v.issuer != "" {
		if iss, _ := claims["iss"].(string); iss != v.issuer {
			return nil, fmt.Errorf("issuer mismatch: %q", iss)
		}
	}
	if !audienceMatches(claims["aud"], v.audience) {
		return nil, fmt.Errorf("audience mismatch: %v", claims["aud"])
	}
	if exp, ok := claims["exp"].(float64); ok {
		if time.Now().Unix() >= int64(exp) {
			return nil, fmt.Errorf("token expired")
		}
	}
	return claims, nil
}

// publicKey returns the RSA key for kid, refreshing JWKS at most hourly.
func (v *identityTokenVerifier) publicKey(kid string) *rsa.PublicKey {
	v.mu.RLock()
	pub, ok := v.keys[kid]
	stale := time.Since(v.fetchedAt) > identityJWKSRefreshInterval
	v.mu.RUnlock()
	if ok && !stale {
		return pub
	}
	if ok && stale {
		// Serve the cached key on this request; refresh in the background
		// path below on the next miss-stale cycle — keep the hot path
		// lock-free. Simple policy: refresh synchronously once, on failure
		// keep serving the cached key.
		if err := v.refresh(); err != nil {
			slog.Warn("identity jwks refresh failed; serving cached keys", "error", err)
		}
		v.mu.RLock()
		defer v.mu.RUnlock()
		return v.keys[kid]
	}
	if err := v.refresh(); err != nil {
		slog.Warn("identity jwks fetch failed", "url", v.jwksURL, "error", err)
		return nil
	}
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.keys[kid]
}

type identityJWK struct {
	Kty string `json:"kty"`
	Kid string `json:"kid"`
	N   string `json:"n"`
	E   string `json:"e"`
}

func (v *identityTokenVerifier) refresh() error {
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(v.jwksURL)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("jwks endpoint status %d", resp.StatusCode)
	}
	var doc struct {
		Keys []identityJWK `json:"keys"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&doc); err != nil {
		return err
	}
	keys := make(map[string]*rsa.PublicKey, len(doc.Keys))
	for _, k := range doc.Keys {
		if k.Kty != "RSA" || k.N == "" || k.E == "" {
			continue
		}
		nBytes, err := base64.RawURLEncoding.DecodeString(k.N)
		if err != nil {
			continue
		}
		eBytes, err := base64.RawURLEncoding.DecodeString(k.E)
		if err != nil {
			continue
		}
		var eInt int
		if len(eBytes) < 4 {
			eInt = int(binary.BigEndian.Uint32(append(make([]byte, 4-len(eBytes)), eBytes...)))
		} else {
			eInt = int(new(big.Int).SetBytes(eBytes).Int64())
		}
		keys[k.Kid] = &rsa.PublicKey{N: new(big.Int).SetBytes(nBytes), E: eInt}
	}
	if len(keys) == 0 {
		return fmt.Errorf("jwks contains no RSA keys")
	}
	v.mu.Lock()
	v.keys = keys
	v.fetchedAt = time.Now()
	v.mu.Unlock()
	return nil
}

// verifyRS256ClaimsigningInput checks the RSASSA-PKCS1-v1_5 signature over
// header.payload and unmarshals the payload into out.
func verifyRS256ClaimsigningInput(signedInput, sigSegment string, pub *rsa.PublicKey, out *map[string]any) error {
	sig, err := base64.RawURLEncoding.DecodeString(sigSegment)
	if err != nil {
		return fmt.Errorf("malformed signature segment")
	}
	digest := sha256.Sum256([]byte(signedInput))
	if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, digest[:], sig); err != nil {
		return fmt.Errorf("signature verification failed")
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.Split(signedInput, ".")[1])
	if err != nil {
		return fmt.Errorf("malformed payload segment")
	}
	if err := json.Unmarshal(payload, out); err != nil {
		return fmt.Errorf("malformed payload json")
	}
	return nil
}

func audienceMatches(aud any, want string) bool {
	switch v := aud.(type) {
	case string:
		return v == want
	case []any:
		for _, a := range v {
			if s, ok := a.(string); ok && s == want {
				return true
			}
		}
	}
	return false
}
