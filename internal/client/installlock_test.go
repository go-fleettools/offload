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
	cmd := exec.Command("sh", "-c", "set -e; umask 022; B="+b+"; "+installLock+"touch "+marker)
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

// A symlink or a FIFO left as install.lock is unlinked and replaced by a regular
// file; the link target is neither written nor chmod'ed.
func TestInstallLockReplacesANonRegularLockFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs sh")
	}
	for _, kind := range []string{"symlink", "fifo"} {
		bin := t.TempDir()
		if err := os.WriteFile(filepath.Join(bin, "flock"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		b := filepath.Join(t.TempDir(), "offload")
		l := filepath.Join(b, "locks")
		if err := os.MkdirAll(l, 0o700); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(t.TempDir(), "victim")
		if err := os.WriteFile(target, []byte("keep"), 0o644); err != nil {
			t.Fatal(err)
		}
		lf := filepath.Join(l, "install.lock")
		if kind == "symlink" {
			if err := os.Symlink(target, lf); err != nil {
				t.Fatal(err)
			}
		} else if err := mkfifo(lf); err != nil {
			t.Skipf("no fifo: %v", err)
		}
		cmd := exec.Command("sh", "-c", "set -e; B="+b+"; "+installLock+"true")
		cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s: %v: %s", kind, err, out)
		}
		fi, err := os.Lstat(lf)
		if err != nil || !fi.Mode().IsRegular() {
			t.Errorf("%s: install.lock is %v (%v), want a regular file", kind, fi, err)
		}
		if ti, err := os.Stat(target); err != nil || ti.Mode().Perm() != 0o644 || ti.Size() != 4 {
			t.Errorf("%s: the link target was touched: %v %v", kind, ti, err)
		}
	}
}

// A second hard link to install.lock (an attacker's path to the same inode) is
// unlinked and replaced by a fresh file; the other link is neither written nor
// chmod'ed.
func TestInstallLockReplacesAHardLinkedLockFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs sh")
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "flock"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	b := filepath.Join(t.TempDir(), "offload")
	l := filepath.Join(b, "locks")
	if err := os.MkdirAll(l, 0o700); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(other, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	lf := filepath.Join(l, "install.lock")
	if err := os.Link(other, lf); err != nil {
		t.Skipf("no hard link: %v", err)
	}
	cmd := exec.Command("sh", "-c", "set -e; B="+b+"; "+installLock+"true")
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	a, err1 := os.Lstat(lf)
	v, err2 := os.Lstat(other)
	if err1 != nil || err2 != nil {
		t.Fatal(err1, err2)
	}
	if os.SameFile(a, v) {
		t.Error("install.lock is still the hard-linked file")
	}
	if v.Mode().Perm() != 0o644 || v.Size() != 4 {
		t.Errorf("the other link was touched: %v size %d", v.Mode().Perm(), v.Size())
	}
}

// runInstallLockOn runs the installLock prefix over an existing, healthy
// install.lock, with the extra fake programs written into the front of PATH.
// It returns the lock's file before the run, its path, the script's error and
// stderr.
func runInstallLockOn(t *testing.T, fake map[string]string) (before os.FileInfo, lf, stderr string, err error) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("needs sh")
	}
	bin := t.TempDir()
	fake["flock"] = "#!/bin/sh\nexit 0\n"
	for name, body := range fake {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	b := filepath.Join(t.TempDir(), "offload")
	l := filepath.Join(b, "locks")
	if err := os.MkdirAll(l, 0o700); err != nil {
		t.Fatal(err)
	}
	lf = filepath.Join(l, "install.lock")
	if err := os.WriteFile(lf, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	before, serr := os.Stat(lf)
	if serr != nil {
		t.Fatal(serr)
	}
	cmd := exec.Command("sh", "-c", "set -e; B="+b+"; "+installLock+"touch "+filepath.Join(l, "ran"))
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
	var se strings.Builder
	cmd.Stderr = &se
	err = cmd.Run()
	_, ranErr := os.Stat(filepath.Join(l, "ran"))
	if (ranErr == nil) != (err == nil) {
		t.Errorf("later command ran=%v but script err=%v", ranErr == nil, err)
	}
	return before, lf, se.String(), err
}

// A healthy install.lock keeps its inode: the script must not unlink it, or a
// trim holding the old inode and an install holding the new one would both run.
func TestInstallLockKeepsAHealthyLockFile(t *testing.T) {
	before, lf, se, err := runInstallLockOn(t, map[string]string{})
	if err != nil {
		t.Fatalf("%v: %s", err, se)
	}
	after, err := os.Stat(lf)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) {
		t.Error("a healthy install.lock was replaced by a new inode")
	}
}

// A symlinked install.lock that cannot be removed (rm fails) refuses the
// install and never reaches the file it points at: the lock subshell must obey
// set -e, so a failed rm is not followed by `: >>` and chmod through the link.
func TestInstallLockRefusesAnUnremovableSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs sh")
	}
	bin := t.TempDir()
	for name, body := range map[string]string{"flock": "#!/bin/sh\nexit 0\n", "mv": "#!/bin/sh\nexit 1\n"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	b := filepath.Join(t.TempDir(), "offload")
	l := filepath.Join(b, "locks")
	if err := os.MkdirAll(l, 0o700); err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(victim, []byte("v"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(l, "install.lock")); err != nil {
		t.Skip(err)
	}
	cmd := exec.Command("sh", "-c", "set -e; B="+b+"; "+installLock+"touch "+filepath.Join(l, "ran"))
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
	if err := cmd.Run(); err == nil {
		t.Error("the script went on past a lock file it could not remove")
	}
	if _, err := os.Stat(filepath.Join(l, "ran")); err == nil {
		t.Error("the install ran")
	}
	fi, err := os.Stat(victim)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o644 {
		t.Errorf("the file behind the symlink was chmod'ed to %v", fi.Mode().Perm())
	}
}

// The script is run exactly as Install sends it, with no `set -e` of the test's
// own: the lock's subshell relies on the script's `set -e`, so a failing step
// (chmod of the locks directory here) must stop it before the install runs.
// Deleting `set -e;` from buildScript makes this test red.
func TestBuildScriptStopsWhenTheLockSetupFails(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs sh")
	}
	home := t.TempDir()
	bin := t.TempDir()
	marker := filepath.Join(t.TempDir(), "installed")
	realChmod, err := exec.LookPath("chmod")
	if err != nil {
		t.Skip(err)
	}
	fakes := map[string]string{
		"flock": "#!/bin/sh\nexit 0\n",
		"chmod": "#!/bin/sh\n[ \"$1\" = 700 ] && exit 1\nexec " + realChmod + " \"$@\"\n",
	}
	for name, body := range fakes {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	goBin := filepath.Join(home, "sdk", "go1.99.9", "bin")
	if err := os.MkdirAll(goBin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(goBin, "go"), []byte("#!/bin/sh\ntouch "+marker+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", "-c", buildScript(`"$HOME/.cache/offload/bin/v1"`, "1.99.9", "v1.0.0"))
	cmd.Env = append(os.Environ(), "HOME="+home, "PATH="+bin+":"+os.Getenv("PATH"))
	if err := cmd.Run(); err == nil {
		t.Error("the script went on after the lock setup failed")
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("the install ran without its lock")
	}
}

// A lock file replaced while an install waited for flock (another install
// repairing the same bad file, or anything else) leaves this install holding an
// unlinked inode: the script must notice and take the lock again. The fake flock
// replaces the file during its first call and logs every call.
func TestInstallLockRetakesAReplacedLockFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs sh")
	}
	bin := t.TempDir()
	b := filepath.Join(t.TempDir(), "offload")
	l := filepath.Join(b, "locks")
	if err := os.MkdirAll(l, 0o700); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(t.TempDir(), "calls")
	lf := filepath.Join(l, "install.lock")
	flock := "#!/bin/sh\necho x >> " + log + "\nif [ ! -e " + log + ".done ]; then : > " + log + ".done; : > " + lf + ".other; mv -f " + lf + ".other " + lf + "; fi\nexit 0\n"
	if err := os.WriteFile(filepath.Join(bin, "flock"), []byte(flock), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", "-c", "set -e; B="+b+"; "+installLock+"true")
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	calls, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(string(calls), "x"); got != 2 {
		t.Errorf("flock was called %d times, want 2 (a replaced lock file must be locked again)", got)
	}
}

// A find that is missing (127) or rejects -links (1) refuses the install and
// leaves the lock file as it was: a file that cannot be judged is never unlinked.
func TestInstallLockRefusesWhenFindCannotJudge(t *testing.T) {
	for _, status := range []string{"1", "127"} {
		before, lf, se, err := runInstallLockOn(t, map[string]string{"find": "#!/bin/sh\nexit " + status + "\n"})
		if err == nil {
			t.Errorf("find exit %s: the script went on", status)
		}
		if !strings.Contains(se, "find(1)") {
			t.Errorf("find exit %s: no explicit message on stderr: %q", status, se)
		}
		after, serr := os.Stat(lf)
		if serr != nil || !os.SameFile(before, after) {
			t.Errorf("find exit %s: the lock file was unlinked (%v)", status, serr)
		}
	}
}
