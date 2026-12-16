package server

import (
    "crypto/hmac"
    "crypto/sha256"
    "encoding/hex"
    "testing"
    "time"
)

func TestBenchHMACVerifyValid(t *testing.T) {
    secret := []byte("test-secret-32-bytes-long-enough!")
    v := newBenchHMACVerifier(secret)
    body := []byte(`{"verdict":"PROMOTE","target_pass_gain":0.12}`)
    mac := hmac.New(sha256.New, secret)
    mac.Write(body)
    sig := hex.EncodeToString(mac.Sum(nil))
    err := v.verify(body, sig, "nonce-1", time.Now())
    if err != nil {
        t.Fatalf("expected valid, got %v", err)
    }
}

func TestBenchHMACVerifyBadSig(t *testing.T) {
    secret := []byte("test-secret-32-bytes-long-enough!")
    v := newBenchHMACVerifier(secret)
    body := []byte(`{"verdict":"PROMOTE"}`)
    err := v.verify(body, "deadbeef", "nonce-2", time.Now())
    if err == nil {
        t.Fatal("expected signature mismatch error")
    }
}

func TestBenchHMACVerifyNonceReplay(t *testing.T) {
    secret := []byte("test-secret-32-bytes-long-enough!")
    v := newBenchHMACVerifier(secret)
    body := []byte(`{"verdict":"PROMOTE"}`)
    mac := hmac.New(sha256.New, secret)
    mac.Write(body)
    sig := hex.EncodeToString(mac.Sum(nil))
    _ = v.verify(body, sig, "nonce-3", time.Now())
    err := v.verify(body, sig, "nonce-3", time.Now())
    if err == nil {
        t.Fatal("expected nonce replay error")
    }
}

func TestBenchHMACVerifyBoundedNonces(t *testing.T) {
    secret := []byte("test-secret-32-bytes-long-enough!")
    v := newBenchHMACVerifier(secret)
    body := []byte(`{"verdict":"PROMOTE"}`)
    mac := hmac.New(sha256.New, secret)
    mac.Write(body)
    sig := hex.EncodeToString(mac.Sum(nil))
    now := time.Now()
    for i := 0; i < benchHMACMaxNonces+10; i++ {
        _ = v.verify(body, sig, string(rune(i)), now)
    }
    if len(v.nonces) > benchHMACMaxNonces {
        t.Fatalf("nonce map grew beyond cap: %d", len(v.nonces))
    }
}

func TestBenchHMACVerifyEmptySecret(t *testing.T) {
    v := newBenchHMACVerifier(nil)
    err := v.verify([]byte("x"), "sig", "n", time.Now())
    if err == nil {
        t.Fatal("expected secret-not-configured error")
    }
}
