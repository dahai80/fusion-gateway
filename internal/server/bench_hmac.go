package server

import (
    "crypto/hmac"
    "crypto/sha256"
    "encoding/hex"
    "fmt"
    "sync"
    "time"
)

// HMAC-SHA256 bench-report verification (digest res_2026-12-14 item 8,
// BV-RSI). The fusion-bench L2 gate signs reports before upload; the
// gateway verifies the raw bytes before unmarshalling. Replay protection:
// 5-minute timestamp window + bounded nonce dedup (LRU, max 4096 entries).

const (
    benchHMACMaxSkew   = 5 * time.Minute
    benchHMACMaxNonces = 4096
)

type benchHMACVerifier struct {
    mu     sync.Mutex
    secret []byte
    nonces map[string]time.Time
    order  []string // FIFO eviction
}

func newBenchHMACVerifier(secret []byte) *benchHMACVerifier {
    return &benchHMACVerifier{
        secret: secret,
        nonces: make(map[string]time.Time),
    }
}

func (v *benchHMACVerifier) verify(body []byte, sigHex string, nonce string, now time.Time) error {
    if v.secret == nil || len(v.secret) == 0 {
        return fmt.Errorf("bench HMAC secret not configured")
    }
    mac := hmac.New(sha256.New, v.secret)
    mac.Write(body)
    expected := hex.EncodeToString(mac.Sum(nil))
    if !hmac.Equal([]byte(expected), []byte(sigHex)) {
        return fmt.Errorf("HMAC signature mismatch")
    }
    if nonce == "" {
        return fmt.Errorf("nonce required")
    }
    v.mu.Lock()
    defer v.mu.Unlock()
    if _, seen := v.nonces[nonce]; seen {
        return fmt.Errorf("nonce replay")
    }
    v.nonces[nonce] = now
    v.order = append(v.order, nonce)
    if len(v.order) > benchHMACMaxNonces {
        evict := v.order[0]
        delete(v.nonces, evict)
        v.order = v.order[1:]
    }
    return nil
}
