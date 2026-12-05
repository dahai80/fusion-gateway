package server

import (
    "encoding/json"
    "io"
    "net/http"
    "net/http/httptest"
    "testing"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/middleware"
    "github.com/fusion-gateway/fusion-gateway/internal/store"
)

// gateway#779 phase 4: a paid PAT call charges the USER's wallet, not the
// tenant pool — consumeWallet must forward the identity sub via
// X-Fusion-User (commerce wallets are keyed (tenant_id, user_sub); the
// absent header targets the shared tenant pool, which would under-charge
// the individual and drain a shared balance nobody spent).
func TestConsumeWalletForwardsUserHeader(t *testing.T) {
    type captured struct {
        user   string
        tenant string
        amount int64
        refID  string
        module string
    }
    got := make(chan captured, 4)
    backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        if r.URL.Path != "/api/wallet/consume" {
            http.NotFound(w, r)
            return
        }
        body, _ := io.ReadAll(r.Body)
        var payload struct {
            Amount int64  `json:"amount"`
            RefID  string `json:"ref_id"`
            Module string `json:"module"`
        }
        _ = json.Unmarshal(body, &payload)
        got <- captured{
            user:   r.Header.Get("X-Fusion-User"),
            tenant: r.Header.Get("X-Fusion-Tenant"),
            amount: payload.Amount,
            refID:  payload.RefID,
            module: payload.Module,
        }
        w.WriteHeader(http.StatusOK)
    }))
    defer backend.Close()

    s := newTestServer()
    s.cfg.Config.TokenEconomy.CommerceURL = backend.URL
    s.consumeWallet(
        &middleware.PATIdentity{Sub: "user-779", TenantID: "tenant-779"},
        &store.RequestLog{ID: "req-779", TotalTokens: 42},
    )

    select {
    case c := <-got:
        if c.user != "user-779" {
            t.Fatalf("X-Fusion-User must carry the PAT sub, got %q", c.user)
        }
        if c.tenant != "tenant-779" {
            t.Fatalf("X-Fusion-Tenant must carry the PAT tenant, got %q", c.tenant)
        }
        if c.amount != 42 || c.refID != "req-779" || c.module != "gateway" {
            t.Fatalf("payload mismatch: amount=%d ref=%s module=%s", c.amount, c.refID, c.module)
        }
    case <-time.After(5 * time.Second):
        t.Fatal("wallet consume call never reached the commerce backend")
    }
}
