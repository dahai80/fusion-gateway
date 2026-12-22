package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestEnsureBinarySkipsReleaseAndWorktreeSources(t *testing.T) {
	repo, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	source, err := os.ReadFile(filepath.Join(repo, "start.sh"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name      string
		release   bool
		worktree  bool
		wantBuild bool
	}{
		{name: "release binary ignores newer worktree source", release: true, worktree: true},
		{name: "development binary ignores newer worktree source", worktree: true},
		{name: "development binary rebuilds for newer source", wantBuild: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := t.TempDir()
			script := filepath.Join(fixture, "start.sh")
			if err := os.WriteFile(script, source, 0700); err != nil {
				t.Fatal(err)
			}
			version := "dev (commit unknown)"
			if tc.release {
				version = "v0.9.260 (commit b43d086e)"
			}
			binaryPath := filepath.Join(fixture, "fusion-gateway")
			binary := fmt.Sprintf("#!/bin/bash\nif [ \"${1:-}\" = \"--version\" ]; then\n    echo 'fusion-gateway %s'\nfi\n", version)
			if err := os.WriteFile(binaryPath, []byte(binary), 0700); err != nil {
				t.Fatal(err)
			}
			fakeBin := filepath.Join(fixture, "bin")
			if err := os.Mkdir(fakeBin, 0700); err != nil {
				t.Fatal(err)
			}
			goLog := filepath.Join(fixture, "go.log")
			fakeGo := fmt.Sprintf("#!/bin/bash\nprintf 'go %%s\\n' \"$*\" >> %q\n", goLog)
			if err := os.WriteFile(filepath.Join(fakeBin, "go"), []byte(fakeGo), 0700); err != nil {
				t.Fatal(err)
			}
			sourceDir := filepath.Join(fixture, "internal", "server")
			if tc.worktree {
				sourceDir = filepath.Join(fixture, ".worktrees", "feature", "internal", "server")
			}
			if err := os.MkdirAll(sourceDir, 0700); err != nil {
				t.Fatal(err)
			}
			sourcePath := filepath.Join(sourceDir, "newer.go")
			if err := os.WriteFile(sourcePath, []byte("package server\n"), 0600); err != nil {
				t.Fatal(err)
			}
			future := time.Now().Add(10 * time.Second)
			if err := os.Chtimes(sourcePath, future, future); err != nil {
				t.Fatal(err)
			}
			scriptText := strings.Replace(string(source), `case "${1:-start}" in`, `case "${ENSURE_BINARY_TEST_COMMAND:-${1:-start}}" in`, 1)
			scriptText = strings.Replace(scriptText, "    *)\n", "    ensure-binary-test) ensure_binary ;;\n    *)\n", 1)
			if err := os.WriteFile(script, []byte(scriptText), 0700); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("/bin/bash", script, "ensure-binary-test")
			cmd.Env = []string{"HOME=" + fixture, "PATH=" + fakeBin + ":" + os.Getenv("PATH")}
			output, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("ensure_binary failed: %v: %s", err, output)
			}
			log, readErr := os.ReadFile(goLog)
			if readErr != nil && !os.IsNotExist(readErr) {
				t.Fatal(readErr)
			}
			built := strings.Contains(string(log), "go build")
			if built != tc.wantBuild {
				t.Fatalf("go build called=%v, want %v; output=%s go=%s", built, tc.wantBuild, output, log)
			}
		})
	}
}

// R4: the rebuild path must stamp the binary identity from the checkout's git
// state so deploys assert a real version instead of "dev (commit unknown)".
func TestEnsureBinaryStampsVersionFromGit(t *testing.T) {
	repo, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	source, err := os.ReadFile(filepath.Join(repo, "start.sh"))
	if err != nil {
		t.Fatal(err)
	}
	fixture := t.TempDir()
	script := filepath.Join(fixture, "start.sh")
	scriptText := strings.Replace(string(source), `case "${ENSURE_BINARY_TEST_COMMAND:-${1:-start}}" in`, `case "${1:-start}" in`, 1)
	scriptText = strings.Replace(scriptText, "    *)\n", "    ensure-binary-test) ensure_binary ;;\n    *)\n", 1)
	if err := os.WriteFile(script, []byte(scriptText), 0700); err != nil {
		t.Fatal(err)
	}
	binaryPath := filepath.Join(fixture, "fusion-gateway")
	stub := fmt.Sprintf("#!/bin/bash\nif [ \"${1:-}\" = \"--version\" ]; then\n    echo 'fusion-gateway dev (commit unknown)'\nfi\n")
	if err := os.WriteFile(binaryPath, []byte(stub), 0700); err != nil {
		t.Fatal(err)
	}
	sourceDir := filepath.Join(fixture, "internal", "server")
	if err := os.MkdirAll(sourceDir, 0700); err != nil {
		t.Fatal(err)
	}
	cmdDir := filepath.Join(fixture, "cmd", "gateway")
	if err := os.MkdirAll(cmdDir, 0700); err != nil {
		t.Fatal(err)
	}
	sourcePath := filepath.Join(sourceDir, "newer.go")
	if err := os.WriteFile(sourcePath, []byte("package server\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cmdDir, "newer.go"), []byte("package main\n"), 0600); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(10 * time.Second)
	if err := os.Chtimes(sourcePath, future, future); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(cmdDir, "newer.go"), future, future); err != nil {
		t.Fatal(err)
	}
	// make the fixture a real checkout with one tagged commit
	gitEnv := append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	run := func(args ...string) {
		c := exec.Command("git", args...)
		c.Dir = fixture
		c.Env = gitEnv
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	run("init")
	run("add", "internal/server/newer.go")
	run("commit", "-m", "init")
	run("tag", "v9.9.9")
	fakeBin := filepath.Join(fixture, "bin")
	if err := os.Mkdir(fakeBin, 0700); err != nil {
		t.Fatal(err)
	}
	goLog := filepath.Join(fixture, "go.log")
	fakeGo := fmt.Sprintf("#!/bin/bash\nprintf 'go %%s\\n' \"$*\" >> %q\n", goLog)
	if err := os.WriteFile(filepath.Join(fakeBin, "go"), []byte(fakeGo), 0700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/bash", script, "ensure-binary-test")
	cmd.Env = []string{"HOME=" + fixture, "PATH=" + fakeBin + ":" + os.Getenv("PATH")}
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("ensure_binary failed: %v: %s", err, output)
	}
	log, readErr := os.ReadFile(goLog)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if !strings.Contains(string(log), "-ldflags") || !strings.Contains(string(log), "-X main.version=v9.9.9") || !strings.Contains(string(log), "-X main.commit=") {
		t.Fatalf("go build missing version ldflags; go=%s output=%s", log, output)
	}
}
