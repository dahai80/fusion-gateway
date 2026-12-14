package server

import (
    "bytes"
    "encoding/json"
    "net/http"
    "net/http/httptest"
    "testing"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/hardware"
    "github.com/fusion-gateway/fusion-gateway/internal/middleware"
    "github.com/fusion-gateway/fusion-gateway/internal/router"
)

func canary836Server(t *testing.T) *Server {
    t.Helper()
    s := &Server{}
    s.cfg = &config.ConfigSnapshot{Config: config.DefaultConfig()}
    e := router.NewEngine(s.cfg, hardware.NewCollector(&s.cfg.Config.Hardware))
    s.router = e
    return s
}

func canary836Mux(s *Server) *http.ServeMux {
    // Handlers mounted bare: withMiddleware's fg-key chain is covered by the
    // middleware tests; these specs target the registry mutation contract.
    mux := http.NewServeMux()
    mux.HandleFunc("/admin/api/canary/register", s.handleCanaryRegister)
    mux.HandleFunc("/admin/api/canary/promote", s.handleCanaryPromote)
    mux.HandleFunc("/admin/api/canary/", s.handleCanaryDelete)
    mux.HandleFunc("/admin/api/canary", s.handleCanaryList)
    return mux
}

func canary836Req(s *Server, method, target string, body any) *httptest.ResponseRecorder {
    var rdr *bytes.Reader
    if body != nil {
        blob, _ := json.Marshal(body)
        rdr = bytes.NewReader(blob)
    } else {
        rdr = bytes.NewReader(nil)
    }
    req := httptest.NewRequest(method, target, rdr)
    if body != nil {
        req.Header.Set("Content-Type", "application/json")
    }
    req = req.WithContext(middleware.ContextWithPrincipal(req.Context(), &middleware.Principal{
        Role: middleware.RoleAdmin,
    }))
    rec := httptest.NewRecorder()
    canary836Mux(s).ServeHTTP(rec, req)
    return rec
}

// Test836_AdminRegisterListPromoteDelete: full trainer lifecycle through
// the admin surface — register at 20%, readback, promote to 100%, delete.
func Test836_AdminRegisterListPromoteDelete(t *testing.T) {
    s := canary836Server(t)

    rec := canary836Req(s, http.MethodPost, "/admin/api/canary/register", canaryRegisterRequest{
        Model: "qwen3.5-4b", Adapter: "lora-nightly", TrafficShare: 0.2, Sticky: true,
    })
    if rec.Code != http.StatusOK {
        t.Fatalf("register: %d %s", rec.Code, rec.Body.String())
    }

    rec = canary836Req(s, http.MethodGet, "/admin/api/canary", nil)
    if rec.Code != http.StatusOK {
        t.Fatalf("list: %d", rec.Code)
    }
    var listed struct {
        Canaries []router.CanaryEntry `json:"canaries"`
    }
    _ = json.Unmarshal(rec.Body.Bytes(), &listed)
    if len(listed.Canaries) != 1 || listed.Canaries[0].Adapter != "lora-nightly" {
        t.Fatalf("list mismatch: %s", rec.Body.String())
    }

    rec = canary836Req(s, http.MethodPost, "/admin/api/canary/promote", canaryPromoteRequest{
        Model: "qwen3.5-4b", Adapter: "lora-nightly",
    })
    if rec.Code != http.StatusOK {
        t.Fatalf("promote: %d %s", rec.Code, rec.Body.String())
    }
    rec = canary836Req(s, http.MethodGet, "/admin/api/canary", nil)
    _ = json.Unmarshal(rec.Body.Bytes(), &listed)
    if len(listed.Canaries) != 1 || listed.Canaries[0].Share != 1 {
        t.Fatalf("promote did not pin share: %s", rec.Body.String())
    }

    rec = canary836Req(s, http.MethodDelete, "/admin/api/canary/lora-nightly", nil)
    if rec.Code != http.StatusOK {
        t.Fatalf("delete: %d", rec.Code)
    }
    rec = canary836Req(s, http.MethodDelete, "/admin/api/canary/lora-nightly", nil)
    if rec.Code != http.StatusNotFound {
        t.Fatalf("double delete: %d", rec.Code)
    }
}

// Test836_AdminValidationErrors: bad bodies and bad shares answer 400, and
// promote of an unknown pair answers 404 — the trainer's fail-soft contract.
func Test836_AdminValidationErrors(t *testing.T) {
    s := canary836Server(t)
    rec := canary836Req(s, http.MethodPost, "/admin/api/canary/register", canaryRegisterRequest{
        Model: "m", Adapter: "a", TrafficShare: 1.5,
    })
    if rec.Code != http.StatusBadRequest {
        t.Fatalf("share > 1: %d", rec.Code)
    }
    rec = canary836Req(s, http.MethodPost, "/admin/api/canary/promote", canaryPromoteRequest{
        Model: "m", Adapter: "ghost",
    })
    if rec.Code != http.StatusNotFound {
        t.Fatalf("ghost promote: %d", rec.Code)
    }
    req := httptest.NewRequest(http.MethodPost, "/admin/api/canary/register", bytes.NewReader([]byte("{nope")))
    rec = httptest.NewRecorder()
    canary836Mux(s).ServeHTTP(rec, req)
    if rec.Code != http.StatusBadRequest {
        t.Fatalf("bad json: %d", rec.Code)
    }
}
