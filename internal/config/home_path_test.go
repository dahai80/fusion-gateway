package config

import (
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
)

func TestExpandPathWithoutHomeUsesCurrentAccount(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix HOME fallback")
	}
	t.Setenv("HOME", "")
	current, err := user.Current()
	if err != nil {
		t.Skipf("current account unavailable: %v", err)
	}
	uid := strconv.Itoa(os.Getuid())
	resolved, err := user.LookupId(uid)
	if err != nil {
		t.Skipf("account database lookup unavailable: %v", err)
	}
	if resolved.HomeDir == "" || resolved.HomeDir != current.HomeDir {
		t.Skipf("account lookup does not resolve current UID %s: current=%q lookup=%q", uid, current.HomeDir, resolved.HomeDir)
	}
	want := filepath.Join(current.HomeDir, ".fusion-cowork", "web_module_key")
	if got := ExpandPath("~/.fusion-cowork/web_module_key"); got != want {
		t.Fatalf("ExpandPath without HOME = %q, want %q", got, want)
	}
	if got := ExpandPath("~"); got != current.HomeDir {
		t.Fatalf("ExpandPath(~) without HOME = %q, want %q", got, current.HomeDir)
	}
}

func TestExpandPathExplicitHomeWinsOverAccount(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	want := filepath.Join(home, ".fusion-cowork", "web_module_key")
	if got := ExpandPath("~/.fusion-cowork/web_module_key"); got != want {
		t.Fatalf("ExpandPath with HOME = %q, want %q", got, want)
	}
}
