package billing

import (
    "os"
    "path/filepath"
    "strings"
    "testing"
)

// GW-009: an unreadable billing_balances.json used to be swallowed silently —
// the ledger started empty, every prepaid key became unenforced postpaid
// capacity, and the corrupt file was later overwritten by the next persist,
// destroying the recovery evidence. The corrupt file must be quarantined and
// the degraded state surfaced.
func TestGW009CorruptLedgerQuarantined(t *testing.T) {
    dir := t.TempDir()
    path := filepath.Join(dir, "billing_balances.json")
    if err := os.WriteFile(path, []byte(`{"key-a":{"balance_tokens":`), 0o600); err != nil {
        t.Fatal(err)
    }
    l := NewLedger(dir)
    if !l.Degraded() {
        t.Fatal("ledger should report Degraded after unreadable balances file")
    }
    matches, err := filepath.Glob(filepath.Join(dir, "billing_balances.json.corrupt-*"))
    if err != nil {
        t.Fatal(err)
    }
    if len(matches) != 1 {
        t.Fatalf("want exactly 1 quarantined copy, got %d (%v)", len(matches), matches)
    }
    b, err := os.ReadFile(matches[0])
    if err != nil {
        t.Fatal(err)
    }
    if !strings.Contains(string(b), "balance_tokens") {
        t.Fatalf("quarantined copy lost original bytes: %s", b)
    }
    if _, err := l.TopUp("new-key", 100, ""); err != nil {
        t.Fatal(err)
    }
    matches2, _ := filepath.Glob(filepath.Join(dir, "billing_balances.json.corrupt-*"))
    if len(matches2) != 1 {
        t.Fatalf("persist overwrote or duplicated quarantine: %v", matches2)
    }
}

func TestGW009ValidLedgerNotDegraded(t *testing.T) {
    dir := t.TempDir()
    l := NewLedger(dir)
    if _, err := l.TopUp("key-a", 500, ""); err != nil {
        t.Fatal(err)
    }
    l2 := NewLedger(dir)
    if l2.Degraded() {
        t.Fatal("valid balances file must not mark ledger Degraded")
    }
    if l2.Balance("key-a") != 500 {
        t.Fatalf("balance after reload = %v, want 500", l2.Balance("key-a"))
    }
}
