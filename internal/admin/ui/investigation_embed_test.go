package ui

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"regexp"
	"strings"
	"testing"
)

func TestInvestigationEmbeddedAssets(t *testing.T) {
	index, err := os.ReadFile("dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	references := regexp.MustCompile(`(?:src|href)="(/admin/[^"]+)"`).FindAllStringSubmatch(string(index), -1)
	if len(references) < 1 {
		t.Fatalf("index must reference generated assets: %s", index)
	}
	expected := map[string]bool{"index.html": true, "manifest.json": true}
	for _, match := range references {
		name := strings.TrimPrefix(match[1], "/admin/")
		if strings.Contains(name, "..") || path.Clean(name) != name {
			t.Fatalf("unsafe asset reference %q", name)
		}
		expected[name] = true
		embedded, err := distFS.ReadFile("dist/" + name)
		if err != nil {
			t.Fatalf("embedded asset %s missing: %v", name, err)
		}
		disk, err := os.ReadFile("dist/" + name)
		if err != nil {
			t.Fatalf("built asset %s missing: %v", name, err)
		}
		if string(embedded) != string(disk) {
			t.Fatalf("embedded asset %s differs from generated build", name)
		}
		req := httptest.NewRequest(http.MethodGet, "/"+name, nil)
		rec := httptest.NewRecorder()
		Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || rec.Body.String() != string(disk) {
			t.Fatalf("handler did not serve generated asset %s: status=%d", name, rec.Code)
		}
	}
	var manifest AdminManifest
	raw, err := os.ReadFile("dist/manifest.json")
	if err != nil || json.Unmarshal(raw, &manifest) != nil || manifest.ID != "fusion-admin" {
		t.Fatalf("invalid generated admin manifest: %s", raw)
	}
	entries, err := os.ReadDir("dist/assets")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if !expected["assets/"+entry.Name()] {
			t.Errorf("stale unreferenced hashed asset %s; rerun npm run build", entry.Name())
		}
	}
	rec := httptest.NewRecorder()
	Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != string(index) {
		t.Fatalf("handler index differs from generated index: status=%d", rec.Code)
	}
}
