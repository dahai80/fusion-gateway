package governor

import (
    "context"
    "net/http"
    "net/http/httptest"
    "testing"
)

func Test952_LanProbeParsesMetrics(t *testing.T) {
    mux := http.NewServeMux()
    mux.HandleFunc("/metrics", func(w http.ResponseWriter, r *http.Request) {
        w.Header().Set("Content-Type", "text/plain")
        _, _ = w.Write([]byte("# HELP num_queue_reqs queued requests\nnum_queue_reqs 4\nkv_cache_usage 0.71\nother_metric 9\n"))
    })
    srv := httptest.NewServer(mux)
    defer srv.Close()

    q, kv, err := LanProbeMetrics(context.Background(), srv.URL+"/metrics")
    if err != nil {
        t.Fatalf("probe failed: %v", err)
    }
    if q != 4 {
        t.Fatalf("queue = %d, want 4", q)
    }
    if kv < 0.709 || kv > 0.711 {
        t.Fatalf("kv = %v, want 0.71", kv)
    }
}

func Test952_LanProbeMissingMetricsFail(t *testing.T) {
    srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        w.WriteHeader(http.StatusOK)
        _, _ = w.Write([]byte("nothing here\n"))
    }))
    defer srv.Close()

    if _, _, err := LanProbeMetrics(context.Background(), srv.URL+"/metrics"); err == nil {
        t.Fatalf("missing metrics lines must error")
    }
}

func Test952_LanProbeHTTPError(t *testing.T) {
    srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        w.WriteHeader(http.StatusServiceUnavailable)
    }))
    defer srv.Close()

    if _, _, err := LanProbeMetrics(context.Background(), srv.URL+"/metrics"); err == nil {
        t.Fatalf("5xx must error")
    }
}
