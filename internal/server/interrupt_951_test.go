package server

import (
    "bytes"
    "net/http"
    "net/http/httptest"
    "testing"

    "github.com/fusion-gateway/fusion-gateway/internal/eventbus"
    "github.com/fusion-gateway/fusion-gateway/internal/interrupt"
)

func Test951_ClassifyEndpointAppliesAndAnswers(t *testing.T) {
    s := &Server{}
    reg := interrupt.NewRegistry()
    sess := eventbus.NewSession("s1", nil, nil)
    if err := sess.Start(); err != nil {
        t.Fatalf("start: %v", err)
    }
    if err := sess.Execute(); err != nil {
        t.Fatalf("execute: %v", err)
    }
    reg.Put("s1", sess)
    s.interruptRegistry = reg

    body := `{"session_id":"s1","state":"EXECUTING","active_epoch":0,"utterance":{"id":"u1","text":"停下","is_final":true,"confidence":0.95}}`
    req := httptest.NewRequest(http.MethodPost, "/gateway/v1/interrupt/classify", bytes.NewReader([]byte(body)))
    rec := httptest.NewRecorder()
    s.handleInterruptClassify(rec, req)

    if rec.Code != http.StatusOK {
        t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
    }
    resp := rec.Body.String()
    for _, want := range []string{`"level":"HARD_ABORT"`, `"applied":true`, `"epoch":1`} {
        if !bytes.Contains([]byte(resp), []byte(want)) {
            t.Fatalf("response missing %s: %s", want, resp)
        }
    }
}

func Test951_ClassifyEndpointDisabled404(t *testing.T) {
    s := &Server{}
    req := httptest.NewRequest(http.MethodPost, "/gateway/v1/interrupt/classify", bytes.NewReader([]byte(`{}`)))
    rec := httptest.NewRecorder()
    s.handleInterruptClassify(rec, req)
    if rec.Code != http.StatusNotFound {
        t.Fatalf("disabled classifier must 404, got %d", rec.Code)
    }
}

func Test951_ClassifyEndpointBadJSON400(t *testing.T) {
    s := &Server{}
    s.interruptRegistry = interrupt.NewRegistry()
    req := httptest.NewRequest(http.MethodPost, "/gateway/v1/interrupt/classify", bytes.NewReader([]byte(`not-json`)))
    rec := httptest.NewRecorder()
    s.handleInterruptClassify(rec, req)
    if rec.Code != http.StatusBadRequest {
        t.Fatalf("bad json must 400, got %d", rec.Code)
    }
}
