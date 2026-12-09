package shell

// #808: ShellPage tier/landmark pass-through validation (fusion-web-shell#213).

import (
    "encoding/json"
    "strings"
    "testing"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
)

func page808(tier, landmark string) config.ShellManifest {
    return config.ShellManifest{
        ID:    "mod-808",
        Title: "Module 808",
        Pages: []config.ShellPage{
            {Route: "/mod-808/detail", Title: "Detail", Tier: tier, Landmark: landmark},
        },
    }
}

func Test808_PageTierValidation(t *testing.T) {
    if err := validateManifestExt(page808("", "")); err != nil {
        t.Fatalf("empty tier/landmark must pass: %v", err)
    }
    if err := validateManifestExt(page808("settings", "")); err != nil {
        t.Fatalf("settings tier must pass: %v", err)
    }
    err := validateManifestExt(page808("hidden", ""))
    if err == nil || !strings.Contains(err.Error(), "tier") {
        t.Fatalf("unknown tier must be rejected, got: %v", err)
    }
}

func Test808_PageLandmarkValidation(t *testing.T) {
    if err := validateManifestExt(page808("", "Workspaces")); err != nil {
        t.Fatalf("plain landmark must pass: %v", err)
    }
    long := strings.Repeat("a", 65)
    err := validateManifestExt(page808("", long))
    if err == nil || !strings.Contains(err.Error(), "landmark exceeds 64") {
        t.Fatalf("65-char landmark must be rejected, got: %v", err)
    }
    if err := validateManifestExt(page808("", strings.Repeat("a", 64))); err != nil {
        t.Fatalf("64-char landmark must pass: %v", err)
    }
    err = validateManifestExt(page808("", "bad\x07bell"))
    if err == nil || !strings.Contains(err.Error(), "printable") {
        t.Fatalf("control-char landmark must be rejected, got: %v", err)
    }
}

// Test808_PageFieldsPassThrough: tier/landmark survive a JSON round trip so
// the serving chain hands them to the shell verbatim.
func Test808_PageFieldsPassThrough(t *testing.T) {
    raw := `{"route":"/mod-808/detail","title":"Detail","tier":"settings","landmark":"Workspaces"}`
    var p config.ShellPage
    if err := json.Unmarshal([]byte(raw), &p); err != nil {
        t.Fatalf("unmarshal: %v", err)
    }
    if p.Tier != "settings" || p.Landmark != "Workspaces" {
        t.Fatalf("fields lost on unmarshal: %+v", p)
    }
    out, err := json.Marshal(p)
    if err != nil {
        t.Fatalf("marshal: %v", err)
    }
    for _, want := range []string{`"tier":"settings"`, `"landmark":"Workspaces"`} {
        if !strings.Contains(string(out), want) {
            t.Fatalf("marshal missing %s: %s", want, out)
        }
    }
}
