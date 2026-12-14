package server

// #823 server-side: X-Fusion-Deadline header parsing.

import (
    "net/http"
    "net/http/httptest"
    "testing"
)

func Test823_DeadlineFromReq(t *testing.T) {
    mk := func(v string) *http.Request {
        r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
        if v != "" {
            r.Header.Set("X-Fusion-Deadline", v)
        }
        return r
    }
    cases := []struct {
        raw  string
        want int
    }{
        {"", 0},
        {"2000", 2000},
        {"  1500  ", 1500},
        {"0", 0},
        {"-5", 0},
        {"abc", 0},
        {"99999999", 0}, // > 24h cap
    }
    for _, c := range cases {
        if got := deadlineFromReq(mk(c.raw)); got != c.want {
            t.Fatalf("deadlineFromReq(%q) = %d, want %d", c.raw, got, c.want)
        }
    }
    if got := deadlineFromReq(nil); got != 0 {
        t.Fatalf("nil request must be 0, got %d", got)
    }
}
