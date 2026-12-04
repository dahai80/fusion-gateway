package shell

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// #776: after a save, no leftover temp file may match the legacy shared
// ".tmp" name or any pid-suffixed residue — handover overlap must not litter
// the data dir.
func TestRegistry_SaveLeavesNoTempResidue(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "shell_manifests.json")
	r := NewRegistry(nil, []string{"http://127.0.0.1:11432"}, 30*time.Second)
	r.SetPersistence(path)
	if err := r.Upsert(validManifest("fusion-agent-studio")); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	for _, e := range entries {
		if filepath.Ext(e.Name()) == ".tmp" {
			t.Fatalf("temp residue left behind: %s", e.Name())
		}
	}
}
