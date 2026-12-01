package correlation

import (
    "encoding/json"
    "strings"
    "testing"
    "time"
)

func TestResolveID(t *testing.T) {
    if got := ResolveID("  client-id-1 "); got != "client-id-1" {
        t.Fatalf("client id honored verbatim: %q", got)
    }
    got := ResolveID("")
    if got == "" || got == "client-id-1" {
        t.Fatalf("empty header must mint an id, got %q", got)
    }
    if got2 := ResolveID("   "); got2 == "" || got2 == got {
        t.Fatalf("whitespace header must mint a fresh id, got %q", got2)
    }
}

func TestMemory_AppendGetRecent(t *testing.T) {
    m := NewMemory(100)
    now := time.Now()
    m.Append(Record{CorrelationID: "c1", Timestamp: now.Add(-2 * time.Hour), Model: "m1", Tenant: "t1", InputTokens: 10, OutputTokens: 5, TotalTokens: 15, StatusCode: 200, Success: true, LatencyMS: 100})
    m.Append(Record{CorrelationID: "c1", Timestamp: now.Add(-1 * time.Hour), Model: "m1", Tenant: "t1", InputTokens: 20, OutputTokens: 8, TotalTokens: 28, StatusCode: 500, LatencyMS: 200})
    m.Append(Record{CorrelationID: "c2", Timestamp: now, Model: "m2", Tenant: "t2"})

    rows, err := m.GetByID("c1", 0)
    if err != nil || len(rows) != 2 {
        t.Fatalf("GetByID c1 = %d rows, err %v", len(rows), err)
    }
    if rows[0].CorrelationID != "c1" || rows[0].InputTokens != 10 {
        t.Fatalf("insertion order preserved: %+v", rows[0])
    }
    limited, _ := m.GetByID("c1", 1)
    if len(limited) != 1 || limited[0].InputTokens != 20 {
        t.Fatalf("limit keeps newest: %+v", limited)
    }
    recent, _ := m.Recent(90*time.Minute, 0)
    if len(recent) != 2 {
        t.Fatalf("recent window = %d rows, want 2", len(recent))
    }
    recentCapped, _ := m.Recent(24*time.Hour, 1)
    if len(recentCapped) != 1 {
        t.Fatalf("recent limit = %d rows, want 1", len(recentCapped))
    }
}

func TestMemory_Aggregate(t *testing.T) {
    m := NewMemory(100)
    now := time.Now()
    m.Append(Record{CorrelationID: "a", Timestamp: now, Model: "m1", Tenant: "t1", InputTokens: 10, OutputTokens: 5, TotalTokens: 15, StatusCode: 200, Success: true, LatencyMS: 100})
    m.Append(Record{CorrelationID: "b", Timestamp: now, Model: "m1", Tenant: "t1", InputTokens: 30, OutputTokens: 15, TotalTokens: 45, StatusCode: 500, LatencyMS: 300, CachedTokens: 7})
    m.Append(Record{CorrelationID: "c", Timestamp: now.AddDate(0, 0, -5), Model: "m2", Tenant: "t2"})

    rows, err := m.Aggregate(now.AddDate(0, 0, -1), now.Add(time.Minute))
    if err != nil || len(rows) != 1 {
        t.Fatalf("aggregate today = %d rows, err %v", len(rows), err)
    }
    r := rows[0]
    if r.Day != now.Format("2006-01-02") || r.Model != "m1" || r.Tenant != "t1" {
        t.Fatalf("group key wrong: %+v", r)
    }
    if r.RequestCount != 2 || r.InputTokens != 40 || r.OutputTokens != 20 || r.TotalTokens != 60 || r.CachedTokens != 7 {
        t.Fatalf("sums wrong: %+v", r)
    }
    if r.AvgLatencyMS != 200 || r.ErrorCount != 1 {
        t.Fatalf("avg/errors wrong: %+v", r)
    }
    all, _ := m.Aggregate(now.AddDate(0, 0, -30), now.Add(time.Minute))
    if len(all) != 2 {
        t.Fatalf("aggregate all = %d rows, want 2", len(all))
    }
    if all[0].Day > all[1].Day {
        t.Fatalf("rows not sorted by day: %+v", all)
    }
}

func TestMemory_Purge(t *testing.T) {
    m := NewMemory(100)
    now := time.Now()
    m.Append(Record{CorrelationID: "old", Timestamp: now.Add(-48 * time.Hour)})
    m.Append(Record{CorrelationID: "old", Timestamp: now.Add(-47 * time.Hour)})
    m.Append(Record{CorrelationID: "new", Timestamp: now})

    removed, err := m.Purge(now.Add(-24 * time.Hour))
    if err != nil || removed != 2 {
        t.Fatalf("purge removed = %d, err %v", removed, err)
    }
    rows, _ := m.GetByID("old", 0)
    if len(rows) != 0 {
        t.Fatalf("old rows survived purge: %d", len(rows))
    }
    keep, _ := m.GetByID("new", 0)
    if len(keep) != 1 {
        t.Fatalf("new row lost in purge: %d", len(keep))
    }
    // Full reindex sanity: append + get after a purge round.
    m.Append(Record{CorrelationID: "new", Timestamp: now})
    again, _ := m.GetByID("new", 0)
    if len(again) != 2 {
        t.Fatalf("post-purge append lost: %d", len(again))
    }
}

func TestMemory_EvictionBound(t *testing.T) {
    m := NewMemory(10)
    for i := 0; i < 25; i++ {
        m.Append(Record{CorrelationID: string(rune('a' + i%26)), Timestamp: time.Now()})
    }
    m.mu.Lock()
    n := len(m.ring)
    m.mu.Unlock()
    if n != 10 {
        t.Fatalf("ring size = %d, want 10", n)
    }
}

// TestRecord_NoBodyFields is the privacy gate (#755 acceptance): the record
// schema must never grow prompt/completion/body/content fields — the
// correlation plane is metadata-only by construction.
func TestRecord_NoBodyFields(t *testing.T) {
    types := []any{Record{}, AggregateRow{}}
    for _, v := range types {
        b, err := json.Marshal(v)
        if err != nil {
            t.Fatalf("marshal %T: %v", v, err)
        }
        s := strings.ToLower(string(b))
        for _, banned := range []string{"prompt", "completion", "body", "content", "message"} {
            if strings.Contains(s, banned) {
                t.Fatalf("%T JSON contains banned field fragment %q: %s", v, banned, s)
            }
        }
    }
}
