package main

import (
    "bytes"
    "context"
    "fmt"
    "os"
    "os/exec"
    "path/filepath"
    "strings"
    "syscall"
    "testing"
    "time"
)

const preflightFixturePort = "11432"

func Test852_BlueGreenPreflightRejectsActiveFileBeforeHandover(t *testing.T) {
    repo, err := filepath.Abs(filepath.Join("..", ".."))
    if err != nil {
        t.Fatal(err)
    }
    fixture := t.TempDir()
    script := filepath.Join(fixture, "start.sh")
    source, err := os.ReadFile(filepath.Join(repo, "start.sh"))
    if err != nil {
        t.Fatal(err)
    }
    if err := os.WriteFile(script, source, 0700); err != nil {
        t.Fatal(err)
    }
    configPath := filepath.Join(fixture, "config.yaml")
    active := []byte("server:\n    port: 61432\n    reuse_port: true\ncloud_routing:\n    strategy: round-robin\ncloud_routing:\n    strategy: weight\n")
    backup := []byte("server:\n    port: 61432\n    reuse_port: true\n")
    if err := os.WriteFile(configPath, active, 0600); err != nil {
        t.Fatal(err)
    }
    if err := os.WriteFile(configPath+".lastgood", backup, 0600); err != nil {
        t.Fatal(err)
    }
    events := filepath.Join(fixture, "events")
    binary := fmt.Sprintf("#!/bin/bash\nprintf 'gateway %%s\\n' \"$*\" >> %q\nif [ \"${1:-}\" = \"--check-config\" ]; then\n    count=\"$(grep -c '^cloud_routing:' \"$3\")\"\n    if [ \"$count\" -gt 1 ]; then\n        printf 'duplicate cloud_routing at line 5\\n' >&2\n        exit 78\n    fi\nfi\n", events)
    binaryPath := filepath.Join(fixture, "fusion-gateway")
    if err := os.WriteFile(binaryPath, []byte(binary), 0700); err != nil {
        t.Fatal(err)
    }

    oldProcess := exec.Command("/bin/bash", "-c", "sleep 120")
    if err := oldProcess.Start(); err != nil {
        t.Fatal(err)
    }
    t.Cleanup(func() {
        _ = oldProcess.Process.Kill()
        _, _ = oldProcess.Process.Wait()
    })
    if err := os.WriteFile(filepath.Join(fixture, ".fusion-gateway.pid"), []byte(fmt.Sprintln(oldProcess.Process.Pid)), 0600); err != nil {
        t.Fatal(err)
    }
    ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
    defer cancel()
    cmd := exec.CommandContext(ctx, "/bin/bash", script, "restart")
    cmd.Env = []string{
        "HOME=" + fixture,
        "PATH=" + os.Getenv("PATH"),
        "FUSION_GW_CONFIG=" + configPath,
        "FUSION_GW_HEALTH_URL=http://127.0.0.1:11432/healthz",
        "FUSION_SKIP_REGISTRY_CHECK=1",
    }
    output, err := cmd.CombinedOutput()
    if ctx.Err() != nil {
        t.Fatalf("isolated restart timed out: %s", output)
    }
    exit, ok := err.(*exec.ExitError)
    if !ok || exit.ExitCode() != 78 {
        t.Fatalf("expected preflight exit 78 before handover, got %v: %s", err, output)
    }
    log, readErr := os.ReadFile(events)
    if readErr != nil {
        t.Fatalf("strict preflight did not run: %v (%s)", readErr, output)
    }
    if !strings.Contains(string(log), "gateway --check-config --config "+configPath) {
        t.Fatalf("active file was not preflighted: %s", log)
    }
    if strings.Contains(string(log), "gateway --config") || strings.Contains(string(log), ".lastgood") {
        t.Fatalf("handover started or backup used: %s", log)
    }
    if oldProcess.ProcessState != nil || oldProcess.Process.Signal(syscall.Signal(0)) != nil {
        t.Fatal("failed preflight terminated the previous process")
    }
    for path, expected := range map[string][]byte{configPath: active, configPath + ".lastgood": backup} {
        actual, readErr := os.ReadFile(path)
        if readErr != nil || !bytes.Equal(actual, expected) {
            t.Fatalf("restart changed %s: %v", filepath.Base(path), readErr)
        }
    }
}

// #1030: preflight must reach a config path containing spaces via
// --config (flag value), not shell-split positional args.
func Test1030_PreflightConfigPathWithSpaces(t *testing.T) {
    repo, err := filepath.Abs(filepath.Join("..", ".."))
    if err != nil {
        t.Fatal(err)
    }
    fixture := t.TempDir()
    script := filepath.Join(fixture, "start.sh")
    source, err := os.ReadFile(filepath.Join(repo, "start.sh"))
    if err != nil {
        t.Fatal(err)
    }
    if err := os.WriteFile(script, source, 0700); err != nil {
        t.Fatal(err)
    }
    spacedDir := filepath.Join(fixture, "my configs")
    if err := os.MkdirAll(spacedDir, 0700); err != nil {
        t.Fatal(err)
    }
    configPath := filepath.Join(spacedDir, "gateway config.yaml")
    broken := []byte("server:\n    port: 61432\ncloud_routing:\n    strategy: round-robin\ncloud_routing:\n    strategy: weight\n")
    if err := os.WriteFile(configPath, broken, 0600); err != nil {
        t.Fatal(err)
    }
    events := filepath.Join(fixture, "events")
    binary := fmt.Sprintf("#!/bin/bash\nprintf 'gateway %%s\\n' \"$*\" >> %q\nif [ \"${1:-}\" = \"--check-config\" ]; then\n    count=\"$(grep -c '^cloud_routing:' \"$3\")\"\n    if [ \"$count\" -gt 1 ]; then\n        printf 'duplicate cloud_routing\\n' >&2\n        exit 78\n    fi\nfi\n", events)
    binaryPath := filepath.Join(fixture, "fusion-gateway")
    if err := os.WriteFile(binaryPath, []byte(binary), 0700); err != nil {
        t.Fatal(err)
    }

    ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
    defer cancel()
    cmd := exec.CommandContext(ctx, "/bin/bash", script, "restart")
    cmd.Env = []string{
        "HOME=" + fixture,
        "PATH=" + os.Getenv("PATH"),
        "FUSION_GW_CONFIG=" + configPath,
        "FUSION_GW_HEALTH_URL=http://127.0.0.1:61432/healthz",
        "FUSION_SKIP_REGISTRY_CHECK=1",
    }
    output, err := cmd.CombinedOutput()
    if ctx.Err() != nil {
        t.Fatalf("isolated restart timed out: %s", output)
    }
    exit, ok := err.(*exec.ExitError)
    if !ok || exit.ExitCode() != 78 {
        t.Fatalf("expected preflight exit 78, got %v: %s", err, output)
    }
    log, readErr := os.ReadFile(events)
    if readErr != nil {
        t.Fatalf("strict preflight did not run: %v (%s)", readErr, output)
    }
    if !strings.Contains(string(log), "gateway --check-config --config "+configPath) {
        t.Fatalf("spaced path was not passed as a single --config value: %s", log)
    }
}
