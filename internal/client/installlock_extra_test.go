// Linux only: the install script runs on the Linux remote and takes its lock
// through /dev/fd/N, which resolves to the open file on Linux, not on macOS.

//go:build linux

package client

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// fish and tcsh read a backslash inside single quotes differently from POSIX
// shells, and shQuote only doubles the quotes: a script with a backslash would be
// sent to them changed. Every script sent through wrapPosix must have none.
func TestScriptsHaveNoBackslash(t *testing.T) {
	scripts := map[string]string{
		"installLock": installLock,
		"buildScript": buildScript(`"$HOME/.cache/offload/bin/v1"`, "1.99.9", "v1.0.0"),
	}
	for name, s := range scripts {
		if strings.Contains(s, `\`) {
			t.Errorf("%s contains a backslash: shQuote is safe under fish and tcsh only without one", name)
		}
	}
	// the control: shQuote of a backslash is not an identity under every shell, so
	// the guard above is what keeps the scripts safe
	if got := shQuote(`a\b`); got != `'a\b'` {
		t.Errorf("shQuote(a\\b) = %s: the assumption of the guard changed", got)
	}
}

// go install must not inherit the lock descriptor (its children would hold the
// lock after the script), while the script keeps the lock until it ends.
func TestGoInstallDoesNotInheritTheLockDescriptor(t *testing.T) {
	requireDevFd(t)
	for _, mutate := range []bool{false, true} {
		home := t.TempDir()
		e := newEnv(t, nil)
		out := filepath.Join(t.TempDir(), "fd9")
		goBin := filepath.Join(home, "sdk", "go1.99.9", "bin")
		if err := os.MkdirAll(goBin, 0o755); err != nil {
			t.Fatal(err)
		}
		fake := "#!/bin/sh\nif [ -e /dev/fd/9 ]; then echo open; else echo closed; fi > " + out + "\n"
		if err := os.WriteFile(filepath.Join(goBin, "go"), []byte(fake), 0o755); err != nil {
			t.Fatal(err)
		}
		script := buildScript(`"$HOME/.cache/offload/bin/v1"`, "1.99.9", "v1.0.0")
		if mutate {
			if !strings.HasSuffix(script, " 9>&-") {
				t.Fatal("buildScript no longer ends with 9>&-: update the test")
			}
			script = strings.TrimSuffix(script, " 9>&-")
		}
		cmd := exec.Command("sh", "-c", script)
		cmd.Env = append(os.Environ(), "HOME="+home, "PATH="+e.bin+":"+os.Getenv("PATH"))
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("mutate=%v: %v: %s", mutate, err, b)
		}
		b, err := os.ReadFile(out)
		if err != nil {
			t.Fatal(err)
		}
		got := strings.TrimSpace(string(b))
		if _, serr := os.Stat("/dev/fd/9"); serr == nil {
			t.Skip("/dev/fd/9 is open in the test itself")
		}
		if want := map[bool]string{false: "closed", true: "open"}[mutate]; got != want {
			t.Errorf("mutate=%v: the fake go saw fd 9 %s, want %s", mutate, got, want)
		}
	}
}

// A default ACL on the locks directory (what makes a fresh install's mode differ
// from 0700 on some hosts) is accepted: the check asks about owner and write
// bits only. Skipped where setfacl is not available.
func TestInstallLockAcceptsADefaultACL(t *testing.T) {
	setfacl, err := exec.LookPath("setfacl")
	if err != nil {
		if os.Getenv("CI") != "" && runtime.GOOS == "linux" {
			t.Fatalf("setfacl is not installed on the CI runner: %v", err)
		}
		t.Skip("setfacl is not installed")
	}
	e := newEnv(t, nil)
	e.lockDir(0o700)
	if out, err := exec.Command(setfacl, "-d", "-m", "u::rwx,g::r-x,o::r-x", e.l).CombinedOutput(); err != nil {
		t.Skipf("the file system takes no ACL: %v: %s", err, out)
	}
	if se, err := e.run(""); err != nil {
		t.Errorf("a locks directory with a default ACL was refused: %v: %s", err, se)
	}
}

// chgrpForeign gives path to a group that is not the caller's primary one: a
// supplementary group of the caller, or any group when running as root. Where
// neither exists the test skips, and on CI it fails: a skip would let the
// mutants of the group test survive unseen.
func chgrpForeign(t *testing.T, path string) {
	t.Helper()
	gid := -1
	if gs, err := os.Getgroups(); err == nil {
		for _, g := range gs {
			if g != os.Getegid() {
				gid = g
				break
			}
		}
	}
	if gid < 0 && os.Geteuid() == 0 {
		gid = os.Getegid() + 1
	}
	if gid >= 0 {
		if err := os.Chown(path, -1, gid); err == nil {
			return
		}
	}
	if os.Getenv("CI") != "" {
		t.Fatalf("CI has no foreign group to give %s to", path)
	}
	t.Skip("no foreign group available to give the directory to")
}

// chownForeign gives path to another user (root only).
func chownForeign(t *testing.T, path string) {
	t.Helper()
	if err := os.Chown(path, os.Geteuid()+1, -1); err != nil {
		t.Skip("cannot give the directory to another user (needs root): ", err)
	}
}
