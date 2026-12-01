package admin

import (
    "encoding/json"
    "net/http"
    "net/http/httptest"
    "testing"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/correlation"
)

// Test755_CorrelationReadAPI: the scripted end-to-end acceptance leg —
// request rows land in the store, the admin read API returns them raw by
// correlation id and aggregated per (day, model, tenant). Strict role gate:
// a viewer gets 403 on the metadata reads.
func Test755_CorrelationReadAPI(t *testing.T) {
    auth := newTestAuth(t)
    h := newTestHandler(t, newMockStore(), auth, "")
    mem := correlation.NewMemory(100)
    h.SetCorrelationStore(mem)
    now := time.Now()
    mem.Append(correlation.Record{CorrelationID: "cid-1", Timestamp: now, Model: "m1", Backend: "fusion-mlx", RouteReason: "local", RequestType: "chat", Tenant: "app-a", StatusCode: 200, Success: true, LatencyMS: 120, InputTokens: 10, OutputTokens: 5, TotalTokens: 15})
    mem.Append(correlation.Record{CorrelationID: "cid-1", Timestamp: now, Model: "m1", Backend: "fusion-mlx", RouteReason: "local", RequestType: "chat", Tenant: "app-a", StatusCode: 200, Success: true, LatencyMS: 80, InputTokens: 12, OutputTokens: 9, TotalTokens: 21})
    mem.Append(correlation.Record{CorrelationID: "cid-2", Timestamp: now, Model: "m2", Backend: "glm", RouteReason: "cloud", RequestType: "chat", Tenant: "app-b", StatusCode: 502, LatencyMS: 900})

    mux := http.NewServeMux()
    h.RegisterRoutes(mux)
    adminToken, _ := auth.GenerateToken("admin", "admin")

    // Raw-by-correlation-id (mining job join leg).
    rec := httptest.NewRecorder()
    req := httptest.NewRequest(http.MethodGet, "/admin/api/correlation/records/cid-1", nil)
    req.Header.Set("Authorization", "Bearer "+adminToken)
    mux.ServeHTTP(rec, req)
    if rec.Code != http.StatusOK {
        t.Fatalf("records/cid-1 = %d: %s", rec.Code, rec.Body.String())
    }
    var raw struct {
        CorrelationID string               `json:"correlation_id"`
        Rows          []correlation.Record `json:"rows"`
    }
    if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
        t.Fatalf("records decode: %v", err)
    }
    if raw.CorrelationID != "cid-1" || len(raw.Rows) != 2 {
        t.Fatalf("records = %d rows for %s", len(raw.Rows), raw.CorrelationID)
    }
    if raw.Rows[0].Tenant != "app-a" || raw.Rows[0].Model != "m1" {
        t.Fatalf("metadata mismatch: %+v", raw.Rows[0])
    }

    // Recent window feed.
    rec = httptest.NewRecorder()
    req = httptest.NewRequest(http.MethodGet, "/admin/api/correlation/records?window_hours=24&limit=10", nil)
    req.Header.Set("Authorization", "Bearer "+adminToken)
    mux.ServeHTTP(rec, req)
    if rec.Code != http.StatusOK {
        t.Fatalf("recent = %d: %s", rec.Code, rec.Body.String())
    }
    var recent struct {
        Count int `json:"count"`
    }
    if err := json.Unmarshal(rec.Body.Bytes(), &recent); err != nil {
        t.Fatalf("recent decode: %v", err)
    }
    if recent.Count != 3 {
        t.Fatalf("recent count = %d, want 3", recent.Count)
    }

    // Aggregates per (day, model, tenant).
    rec = httptest.NewRecorder()
    req = httptest.NewRequest(http.MethodGet, "/admin/api/correlation/aggregate?window_hours=24", nil)
    req.Header.Set("Authorization", "Bearer "+adminToken)
    mux.ServeHTTP(rec, req)
    if rec.Code != http.StatusOK {
        t.Fatalf("aggregate = %d: %s", rec.Code, rec.Body.String())
    }
    var agg struct {
        Rows []correlation.AggregateRow `json:"rows"`
    }
    if err := json.Unmarshal(rec.Body.Bytes(), &agg); err != nil {
        t.Fatalf("aggregate decode: %v", err)
    }
    if len(agg.Rows) != 2 {
        t.Fatalf("aggregate rows = %d, want 2", len(agg.Rows))
    }
    byModel := map[string]correlation.AggregateRow{}
    for _, r := range agg.Rows {
        byModel[r.Model] = r
    }
    m1 := byModel["m1"]
    if m1.RequestCount != 2 || m1.TotalTokens != 36 || m1.AvgLatencyMS != 100 {
        t.Fatalf("m1 aggregate wrong: %+v", m1)
    }
    if byModel["m2"].ErrorCount != 1 {
        t.Fatalf("m2 error count wrong: %+v", byModel["m2"])
    }

    // Strict role: viewer (non-admin) rejected on all correlation reads.
    viewerToken, _ := auth.GenerateToken("viewer", "viewer")
    for _, p := range []string{
        "/admin/api/correlation/records/cid-1",
        "/admin/api/correlation/records",
        "/admin/api/correlation/aggregate",
    } {
        rec := httptest.NewRecorder()
        req := httptest.NewRequest(http.MethodGet, p, nil)
        req.Header.Set("Authorization", "Bearer "+viewerToken)
        mux.ServeHTTP(rec, req)
        if rec.Code != http.StatusForbidden {
            t.Fatalf("viewer %s = %d, want 403", p, rec.Code)
        }
    }
}

// Test755_CorrelationUnavailable: without a store the endpoints answer 503,
// never panic.
func Test755_CorrelationUnavailable(t *testing.T) {
    auth := newTestAuth(t)
    h := newTestHandler(t, newMockStore(), auth, "")
    mux := http.NewServeMux()
    h.RegisterRoutes(mux)
    adminToken, _ := auth.GenerateToken("admin", "admin")
    for _, p := range []string{
        "/admin/api/correlation/records/cid-1",
        "/admin/api/correlation/records",
        "/admin/api/correlation/aggregate",
    } {
        rec := httptest.NewRecorder()
        req := httptest.NewRequest(http.MethodGet, p, nil)
        req.Header.Set("Authorization", "Bearer "+adminToken)
        mux.ServeHTTP(rec, req)
        if rec.Code != http.StatusServiceUnavailable {
            t.Fatalf("no-store %s = %d, want 503", p, rec.Code)
        }
    }
}
