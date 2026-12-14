package server

// #833 server-side: X-Fusion-Escalation header carries last_error_class
// through to the router request (fail-closed guard-block gate input).

import (
    "net/http"
    "net/http/httptest"
    "testing"
)

func Test833_EscalationFromClass(t *testing.T) {
    mk := func(v string) *http.Request {
        r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
        if v != "" {
            r.Header.Set("X-Fusion-Escalation", v)
        }
        return r
    }
    cases := []struct {
        raw              string
        wantFail         int
        wantCode         string
        wantClass        string
    }{
        {"", 0, "", ""},
        {`{"consecutive_failures":3,"last_error_code":"ctx_overflow","last_error_class":"operational"}`, 3, "ctx_overflow", "operational"},
        {`{"consecutive_failures":2,"last_error_code":"guard_deny","last_error_class":"security"}`, 2, "guard_deny", "security"},
        {`{"consecutive_failures":2}`, 2, "", ""},
        {"not json", 0, "", ""},
        {`{"consecutive_failures":-1}`, 0, "", ""},
    }
    for _, c := range cases {
        f, code, class := escalationFromReq(mk(c.raw))
        if f != c.wantFail || code != c.wantCode || class != c.wantClass {
            t.Fatalf("escalationFromReq(%q) = (%d,%q,%q), want (%d,%q,%q)", c.raw, f, code, class, c.wantFail, c.wantCode, c.wantClass)
        }
    }
    f, _, _ := escalationFromReq(nil)
    if f != 0 {
        t.Fatalf("nil request must be 0, got %d", f)
    }
}
