package admin

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/fusion-gateway/fusion-gateway/internal/insights"
)

func TestInsightsSLORequiresStrictAdmin(t *testing.T) {
	h := &Handler{auth: &AdminAuth{}, insights: &insights.Service{}}
	request := httptest.NewRequest(http.MethodPost, "/admin/api/insights/slo", bytes.NewBufferString(`{"window":{"period":"24h","granularity":"hour"}}`))
	recorder := httptest.NewRecorder()
	h.requireAdminRoleStrict(h.handleInsightsSLO)(recorder, request)
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("missing token returned %d, want 401", recorder.Code)
	}
}

func TestInsightsSLOHandlerValidation(t *testing.T) {
	tests := []struct {
		name string
		body string
		want int
	}{
		{"method", `{"window":{"period":"24h","granularity":"hour"}}`, http.StatusMethodNotAllowed},
		{"invalid JSON", `{`, http.StatusBadRequest},
		{"missing window", `{}`, http.StatusBadRequest},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			h := &Handler{insights: &insights.Service{}}
			method := http.MethodPost
			if test.name == "method" {
				method = http.MethodGet
			}
			request := httptest.NewRequest(method, "/admin/api/insights/slo", bytes.NewBufferString(test.body))
			recorder := httptest.NewRecorder()
			h.handleInsightsSLO(recorder, request)
			if recorder.Code != test.want {
				t.Fatalf("returned %d, want %d; body=%s", recorder.Code, test.want, recorder.Body.String())
			}
		})
	}
}

func TestInsightsSLOHandlerUnavailable(t *testing.T) {
	h := &Handler{}
	request := httptest.NewRequest(http.MethodPost, "/admin/api/insights/slo", bytes.NewBufferString(`{}`))
	recorder := httptest.NewRecorder()
	h.handleInsightsSLO(recorder, request)
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("returned %d, want 503", recorder.Code)
	}
}

func TestInsightsSLOHandlerDecodesInvestigation(t *testing.T) {
	body, err := json.Marshal(insights.Investigation{Window: insights.InvestigationWindow{Period: "24h", Granularity: "hour"}, Filters: insights.InvestigationFilters{Model: "qwen"}})
	if err != nil {
		t.Fatal(err)
	}
	var investigation insights.Investigation
	if err := json.Unmarshal(body, &investigation); err != nil {
		t.Fatal(err)
	}
	if investigation.Filters.Model != "qwen" || investigation.Window.Period != "24h" {
		t.Fatalf("investigation lost filters: %#v", investigation)
	}
}
