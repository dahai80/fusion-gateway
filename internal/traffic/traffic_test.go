package traffic

import (
    "strings"
    "testing"
)

func TestBucket(t *testing.T) {
    cases := map[int]string{
        0:     "<512",
        511:   "<512",
        512:   "512-2k",
        2047:  "512-2k",
        2048:  "2k-8k",
        8191:  "2k-8k",
        8192:  "8k-32k",
        32767: "8k-32k",
        32768: "32k+",
    }
    for tokens, want := range cases {
        if got := Bucket(tokens); got != want {
            t.Errorf("Bucket(%d) = %q, want %q", tokens, got, want)
        }
    }
}

func TestCompute_SHAAndParams(t *testing.T) {
    s := NewStore()
    f := s.Compute("hello world", RequestParams{MaxTokens: 100, Temperature: 0.7, Stream: true, ToolsCount: 2}, "")
    if len(f.PromptSHA256) != 64 {
        t.Fatalf("sha len = %d", len(f.PromptSHA256))
    }
    if f.LengthBucket != "<512" || f.MaxTokens != 100 || f.Temperature != 0.7 || !f.Stream || f.ToolsCount != 2 {
        t.Fatalf("params wrong: %+v", f)
    }
    if f.PrefixOverlap != -1 {
        t.Fatalf("no session must be -1, got %v", f.PrefixOverlap)
    }
}

func TestCompute_PrefixOverlap(t *testing.T) {
    s := NewStore()
    base := strings.Repeat("system prompt context. ", 100) + "question one"
    f1 := s.Compute(base, RequestParams{}, "sess-1")
    if f1.PrefixOverlap != -1 {
        t.Fatalf("first request overlap = %v, want -1", f1.PrefixOverlap)
    }
    // Same long prefix, different tail: overlap must be high. The scan is
    // capped at HeadKeep bytes, so a 2312-byte prompt tops out at
    // HeadKeep/len ~ 0.88 — assert the capped but still-strong signal.
    f2 := s.Compute(strings.Repeat("system prompt context. ", 100)+"question two", RequestParams{}, "sess-1")
    if f2.PrefixOverlap < 0.8 {
        t.Fatalf("shared-prefix overlap = %v, want >= 0.8", f2.PrefixOverlap)
    }
    // Same session, unrelated prompt: near zero.
    f3 := s.Compute("totally different content entirely", RequestParams{}, "sess-1")
    if f3.PrefixOverlap > 0.1 {
        t.Fatalf("unrelated overlap = %v, want <= 0.1", f3.PrefixOverlap)
    }
    // Different session: no history.
    f4 := s.Compute(base, RequestParams{}, "sess-2")
    if f4.PrefixOverlap != -1 {
        t.Fatalf("new session overlap = %v, want -1", f4.PrefixOverlap)
    }
}

func TestStore_EvictionBound(t *testing.T) {
    s := NewStore()
    for i := 0; i < MaxSessions+10; i++ {
        s.Compute("prompt", RequestParams{}, "sess")
        s.Compute("prompt", RequestParams{}, string(rune('a'+i%26))+string(rune(i)))
    }
    s.mu.Lock()
    n := len(s.sessions)
    s.mu.Unlock()
    if n > MaxSessions {
        t.Fatalf("store size = %d, want <= %d", n, MaxSessions)
    }
}

func TestNormalizeSessionID(t *testing.T) {
    if got := NormalizeSessionID(" s1 ", "c1", "sp1"); got != "s1" {
        t.Fatalf("header priority: %q", got)
    }
    if got := NormalizeSessionID("", "c1", "sp1"); got != "c1" {
        t.Fatalf("chat fallback: %q", got)
    }
    if got := NormalizeSessionID("", "", "sp1"); got != "sp1" {
        t.Fatalf("space fallback: %q", got)
    }
    if got := NormalizeSessionID("", "", ""); got != "" {
        t.Fatalf("empty: %q", got)
    }
}
