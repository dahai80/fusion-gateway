package server

import (
    "net/http"
    "net/http/httptest"
    "os"
    "path/filepath"
    "strings"
    "testing"

    "github.com/fusion-gateway/fusion-gateway/internal/billing"
    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/middleware"
)

// GW-009: when the prepaid ledger is degraded (unreadable balances file),
// HasBalance is false for every key and previously-prepaid keys convert into
// unbilled postpaid capacity. Default stays availability-first (admit, log
// loudly); billing.fail_closed opts into rejecting at the gate while the
// ledger is unrecovered.
func gw009CorruptLedgerServer(t *testing.T) *Server {
    t.Helper()
    s := newTestServer()
    dir := t.TempDir()
    if err := os.WriteFile(filepath.Join(dir, "billing_balances.json"), []byte(`{corrupt`), 0o600); err != nil {
        t.Fatal(err)
    }
    s.billingLedger = billing.NewLedger(dir)
    s.cfg.Config.Billing.Enabled = true
    return s
}

func gw009BillingReq() *http.Request {
    req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
    return req.WithContext(middleware.ContextWithPrincipal(req.Context(), &middleware.Principal{
        AuthMethod: "api-key",
        KeyConfig:  &config.AuthKeyConfig{Name: "was-prepaid"},
    }))
}

func TestGW009DegradedDefaultAdmits(t *testing.T) {
    s := gw009CorruptLedgerServer(t)
    h := s.billingGate()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        w.WriteHeader(http.StatusOK)
    }))
    rec := httptest.NewRecorder()
    h.ServeHTTP(rec, gw009BillingReq())
    if rec.Code != http.StatusOK {
        t.Fatalf("default (availability-first): expected 200, got %d", rec.Code)
    }
}

func TestGW009DegradedFailClosedRejects(t *testing.T) {
    s := gw009CorruptLedgerServer(t)
    s.cfg.Config.Billing.FailClosed = true
    h := s.billingGate()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        w.WriteHeader(http.StatusOK)
    }))
    rec := httptest.NewRecorder()
    h.ServeHTTP(rec, gw009BillingReq())
    if rec.Code != http.StatusServiceUnavailable {
        t.Fatalf("fail_closed + degraded: expected 503, got %d", rec.Code)
    }
    if !strings.Contains(rec.Body.String(), "BILLING_UNAVAILABLE") {
        t.Fatalf("body missing code: %s", rec.Body.String())
    }
}

func TestGW009FailClosedHealthyLedgerAdmits(t *testing.T) {
    s := newTestServer()
    s.billingLedger = billing.NewLedger(t.TempDir())
    if _, err := s.billingLedger.TopUp("funded", 500, ""); err != nil {
        t.Fatal(err)
    }
    s.cfg.Config.Billing.Enabled = true
    s.cfg.Config.Billing.FailClosed = true
    h := s.billingGate()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        w.WriteHeader(http.StatusOK)
    }))
    rec := httptest.NewRecorder()
    h.ServeHTTP(rec, gw009BillingReq())
    if rec.Code != http.StatusOK {
        t.Fatalf("fail_closed with healthy ledger: expected 200, got %d", rec.Code)
    }
}
