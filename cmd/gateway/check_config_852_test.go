package main

import (
    "bytes"
    "os"
    "os/exec"
    "path/filepath"
    "strings"
    "testing"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
)

func Test852_ConfigCheckProcess(t *testing.T) {
    if path := os.Getenv("FG_TEST_852_CONFIG"); path != "" {
        os.Args = []string{os.Args[0], "--check-config", "--config", path}
        main()
    }
}

func Test852_ConfigCheckRejectsDuplicateWithoutRecovery(t *testing.T) {
    dir := t.TempDir()
    path := filepath.Join(dir, "config.yaml")
    valid := []byte("server:\n    port: 11432\ncloud_routing:\n    strategy: round-robin\n")
    broken := append(bytes.Clone(valid), []byte("cloud_routing:\n    strategy: weight\n")...)
    for name, value := range map[string][]byte{path: broken, config.LastGoodPath(path): valid} {
        if err := os.WriteFile(name, value, 0600); err != nil {
            t.Fatal(err)
        }
    }

    cmd := exec.Command(os.Args[0], "-test.run=^Test852_ConfigCheckProcess$")
    cmd.Env = []string{"FG_TEST_852_CONFIG=" + path, "PATH=" + os.Getenv("PATH")}
    out, err := cmd.CombinedOutput()
    if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != config.ExitCodeConfigFatal {
        t.Fatalf("expected EX_CONFIG for the active file, got %v: %s", err, out)
    }
    if !strings.Contains(string(out), "cloud_routing") || !strings.Contains(string(out), "line 5:") || strings.Contains(string(out), "config OK") {
        t.Fatalf("expected the duplicate key and line, got %s", out)
    }
    for name, want := range map[string][]byte{path: broken, config.LastGoodPath(path): valid} {
        got, err := os.ReadFile(name)
        if err != nil || !bytes.Equal(got, want) {
            t.Fatalf("preflight changed %s: %v", filepath.Base(name), err)
        }
    }
    files, err := filepath.Glob(path + ".corrupt-*")
    if err != nil || len(files) != 0 {
        t.Fatalf("preflight must not quarantine: %v (%v)", files, err)
    }
}
