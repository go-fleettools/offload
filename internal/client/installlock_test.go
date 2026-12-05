package client

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// runInstallLock runs the real installLock prefix under sh with a fake flock(1)
// (macOS has none) that exits flockStatus, then a marker command.
func runInstallLock(t *testing.T, flockStatus string, wide bool) (b string, stderr string, err error) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("needs sh")
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "flock"), []byte("#!/bin/sh\nexit "+flockStatus+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	b = filepath.Join(t.TempDir(), "offload")
	if err := os.MkdirAll(b, 0o755); err != nil {
		t.Fatal(err)
	}
	if wide {
		// A directory and file left by an older install, wider than 0700/0600.
		l := filepath.Join(b, "locks")
		if err := os.MkdirAll(l, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(l, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(l, "install.lock"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(filepath.Join(l, "install.lock"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	marker := filepath.Join(t.TempDir(), "ran")
	cmd := exec.Command("sh", "-c", "umask 022; B="+b+"; "+installLock+"touch "+marker)
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
	var se strings.Builder
	cmd.Stderr = &se
	err = cmd.Run()
	_, serr := os.Stat(marker)
	if (serr == nil) != (err == nil) {
		t.Errorf("later command ran=%v but script err=%v", serr == nil, err)
	}
	return b, se.String(), err
}

func TestInstallLockModesAreNarrowed(t *testing.T) {
	for _, wide := range []bool{false, true} {
		checkInstallLockModes(t, wide)
	}
}

func checkInstallLockModes(t *testing.T, wide bool) {
	b, _, err := runInstallLock(t, "0", wide)
	if err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]os.FileMode{
		filepath.Join(b, "locks"):                 0o700,
		filepath.Join(b, "locks", "install.lock"): 0o600,
	} {
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != want {
			t.Errorf("%s is %v, want %v", p, fi.Mode().Perm(), want)
		}
	}
}

func TestInstallLockTimeoutIsAnExplicitFailure(t *testing.T) {
	_, se, err := runInstallLock(t, "1", false)
	if err == nil {
		t.Fatal("a flock that times out must fail the script")
	}
	if !strings.Contains(se, "could not take the agent's install lock") {
		t.Errorf("no explicit message on stderr: %q", se)
	}
}
