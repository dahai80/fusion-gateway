package config

import (
	"os"
	"path/filepath"
	"testing"
)

func writeClusterTokenConfig(t *testing.T, token string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	content := `
server:
  host: "0.0.0.0"
  port: 8100
cluster:
  enabled: true
  mode: master
  master:
    address: "http://127.0.0.1:11452"
    shared_token: "` + token + `"
`
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestClusterMasterSharedTokenEnvLoad(t *testing.T) {
	path := writeClusterTokenConfig(t, "")
	t.Setenv("FUSION_CLUSTER_TOKEN", "cluster-token-fixture")

	snap, err := Load(path)
	if err != nil {
		t.Fatalf("load failed: %v", err)
	}
	if got := snap.Config.Cluster.Master.SharedToken; got != "cluster-token-fixture" {
		t.Fatalf("shared token: want environment fixture, got %q", got)
	}
}

func TestClusterMasterSharedTokenEnvReload(t *testing.T) {
	path := writeClusterTokenConfig(t, "")
	t.Setenv("FUSION_CLUSTER_TOKEN", "cluster-token-fixture")

	snap, err := Reload(path)
	if err != nil {
		t.Fatalf("reload failed: %v", err)
	}
	if got := snap.Config.Cluster.Master.SharedToken; got != "cluster-token-fixture" {
		t.Fatalf("shared token: want environment fixture, got %q", got)
	}
}

func TestClusterMasterSharedTokenFileFallback(t *testing.T) {
	path := writeClusterTokenConfig(t, "file-token-fixture")
	t.Setenv("FUSION_CLUSTER_TOKEN", os.Getenv("FUSION_CLUSTER_TOKEN"))
	if err := os.Unsetenv("FUSION_CLUSTER_TOKEN"); err != nil {
		t.Fatalf("unset cluster token: %v", err)
	}

	snap, err := Load(path)
	if err != nil {
		t.Fatalf("load failed: %v", err)
	}
	if got := snap.Config.Cluster.Master.SharedToken; got != "file-token-fixture" {
		t.Fatalf("shared token: want file fixture, got %q", got)
	}
}
