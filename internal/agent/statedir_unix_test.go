//go:build !windows

package agent

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/go-fleettools/offload/internal/wire"
)

// mkdirMode makes a directory with exactly mode, whatever the umask.
func mkdirMode(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func modeOf(t *testing.T, path string) os.FileMode {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Mode() &^ os.ModeDir
}

// MkdirAll leaves an existing directory as it is, so a state directory made
// under umask 002 stayed writable by the group. A run closes the base and runs/
// to everybody else: the directories below the base (bin, the caches) may still
// be writable by the group, and a closed base puts them out of its reach.
func TestServeClosesTheStateDirectories(t *testing.T) {
	for _, c := range []struct{ before, after os.FileMode }{
		{0o775, 0o700},
		{0o777, 0o700},
		{0o720, 0o700},
		{0o702, 0o700},
		{0o755, 0o700},
		{0o711, 0o700},
		{0o775 | os.ModeSetgid, 0o700 | os.ModeSetgid},
		{0o700, 0o700},
	} {
		t.Run(c.before.String(), func(t *testing.T) {
			cfg := serveCfg(t, "")
			runs := filepath.Join(cfg.Base, "runs")
			mkdirMode(t, runs, c.before)
			mkdirMode(t, cfg.Base, c.before)
			f := script("true")
			if e := serveLiveUpload(t, cfg, execHello(f), f).exit(t); e.Code != 0 {
				t.Fatalf("%+v", e)
			}
			for _, d := range []string{cfg.Base, runs} {
				if got := modeOf(t, d); got != c.after {
					t.Errorf("%s: mode %v after a run, want %v", filepath.Base(d), got, c.after)
				}
			}
		})
	}
}

// Both directories are closed before anything else is done with them: a run
// refused for its disk, before the upload, leaves them closed. Closing runs/
// after a run directory was made in it let another member of the group swap
// that directory first.
func TestServeClosesTheStateDirectoriesFirst(t *testing.T) {
	cfg := serveCfg(t, "")
	runs := filepath.Join(cfg.Base, "runs")
	mkdirMode(t, runs, 0o775)
	mkdirMode(t, cfg.Base, 0o775)
	cfg.Free = func(string) (uint64, error) { return 3 << 30, nil }
	h := execHello()
	h.MinFree = 5 << 30
	serveBytes(t, cfg, hellos(t, h)).refusal(t, wire.CodeDisk, "bytes free")
	for _, d := range []string{cfg.Base, runs} {
		if got := modeOf(t, d); got != 0o700 {
			t.Errorf("%s: mode %v after the refusal, want 0700", filepath.Base(d), got)
		}
	}
}

// A base that cannot be closed refuses the run before the upload, and nothing is
// made in it. There is no runs/ here, so only the base can be what is refused.
func TestServeRefusesABaseItCannotClose(t *testing.T) {
	cfg := serveCfg(t, "")
	mkdirMode(t, cfg.Base, 0o775)
	old := geteuid
	geteuid = func() int { return os.Geteuid() + 1 }
	t.Cleanup(func() { geteuid = old })
	r := serveBytes(t, cfg, hellos(t, execHello()))
	r.refusal(t, wire.CodeProtocol, "state directory: ")
	r.refusal(t, wire.CodeProtocol, "its owner or root")
	if got := modeOf(t, cfg.Base); got != 0o775 {
		t.Errorf("the base was chmod'ed to %v", got)
	}
	left, err := os.ReadDir(cfg.Base)
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 0 {
		t.Errorf("the refused run left %v in the base", left)
	}
}

// The base may be a link, the user's own layout: its target is what is closed.
// runs/ is the agent's own, so a link there was planted: the run is refused
// before the upload and the target keeps its mode.
func TestServeStateDirectoryLinks(t *testing.T) {
	t.Run("base", func(t *testing.T) {
		cfg := serveCfg(t, "")
		real := filepath.Join(t.TempDir(), "real")
		mkdirMode(t, real, 0o775)
		cfg.Base = filepath.Join(t.TempDir(), "state")
		if err := os.Symlink(real, cfg.Base); err != nil {
			t.Skip(err)
		}
		f := script("true")
		if e := serveLiveUpload(t, cfg, execHello(f), f).exit(t); e.Code != 0 {
			t.Fatalf("%+v", e)
		}
		if got := modeOf(t, real); got != 0o700 {
			t.Errorf("the target of the base link has mode %v, want 0700", got)
		}
	})
	for _, mode := range []os.FileMode{0o775, 0o755, 0o700} {
		t.Run("runs to "+mode.String(), func(t *testing.T) {
			cfg := serveCfg(t, "")
			real := filepath.Join(t.TempDir(), "real")
			mkdirMode(t, real, mode)
			runs := filepath.Join(cfg.Base, "runs")
			if err := os.Symlink(real, runs); err != nil {
				t.Skip(err)
			}
			r := serveBytes(t, cfg, hellos(t, execHello()))
			r.refusal(t, wire.CodeProtocol, "run directory: ")
			r.refusal(t, wire.CodeProtocol, runs)
			if got := modeOf(t, real); got != mode {
				t.Errorf("the target of the link was chmod'ed to %v", got)
			}
		})
	}
}

// A run directory is always made by the run: one already there is refused, even
// empty, and left as it is.
func TestServeRefusesARunDirectoryItDidNotMake(t *testing.T) {
	old := randName
	t.Cleanup(func() { randName = old })
	randName = func() string { return "fixed" }
	cfg := serveCfg(t, "")
	planted := filepath.Join(cfg.Base, "runs", "fixed")
	mkdirMode(t, planted, 0o755)
	// recent, so the collection leaves it alone
	if err := os.Chtimes(planted, time.Now(), time.Now()); err != nil {
		t.Fatal(err)
	}
	f := script("true")
	serveLiveUpload(t, cfg, execHello(f), f).refusal(t, wire.CodeProtocol, "exists")
	if got := modeOf(t, planted); got != 0o755 {
		t.Errorf("the directory already there has mode %v, want 0755", got)
	}
	allFree(t, cfg)
}

// runs/ that can no longer be made once the queue is over: a file took its name
// after the directories were closed. The error names runs/, not the run directory
// that could not have been made in it.
func TestServeRefusesRunsItCannotMake(t *testing.T) {
	cfg := serveCfg(t, "")
	runs := filepath.Join(cfg.Base, "runs")
	old := randName
	t.Cleanup(func() { randName = old })
	randName = func() string {
		if err := os.WriteFile(runs, nil, 0o600); err != nil {
			t.Error(err)
		}
		return "fixed"
	}
	f := script("true")
	r := serveLiveUpload(t, cfg, execHello(f), f)
	r.refusal(t, wire.CodeProtocol, "run directory: ")
	r.refusal(t, wire.CodeProtocol, runs+": ")
	allFree(t, cfg)
}

// A run directory nothing can be made in: the umask takes every permission from
// it, as it is made.
func TestServeRefusesARunDirectoryItCannotUse(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root may write in any directory")
	}
	cfg := serveCfg(t, "")
	mkdirMode(t, filepath.Join(cfg.Base, "runs"), 0o700)
	old, mask := randName, syscall.Umask(0o022)
	syscall.Umask(mask)
	t.Cleanup(func() {
		randName = old
		syscall.Umask(mask)
	})
	randName = func() string {
		syscall.Umask(0o777)
		return "fixed"
	}
	f := script("true")
	r := serveLiveUpload(t, cfg, execHello(f), f)
	syscall.Umask(mask)
	r.refusal(t, wire.CodeProtocol, filepath.Join("fixed", "tmp"))
	allFree(t, cfg)
}

func TestCloseDirRefuses(t *testing.T) {
	t.Run("a missing directory", func(t *testing.T) {
		defer func() {
			if r := recover(); r != nil {
				t.Errorf("closeDir panicked (%v), want the open error", r)
			}
		}()
		if err := closeDir(filepath.Join(t.TempDir(), "none")); !os.IsNotExist(err) {
			t.Errorf("got %v, want the open error", err)
		}
	})
	t.Run("another user's directory", func(t *testing.T) {
		dir := t.TempDir()
		mkdirMode(t, dir, 0o755)
		old := geteuid
		geteuid = func() int { return os.Geteuid() + 1 }
		defer func() { geteuid = old }()
		if err := closeDir(dir); err == nil || !strings.Contains(err.Error(), "its owner or root") {
			t.Errorf("got %v, want a refusal naming who can fix it", err)
		}
		if got := modeOf(t, dir); got != 0o755 {
			t.Errorf("it was chmod'ed to %v", got)
		}
	})
	t.Run("a directory whose chmod fails", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root may chmod any directory")
		}
		fi, err := os.Stat("/tmp/.")
		if err != nil || fi.Mode().Perm()&0o004 == 0 {
			t.Skip("no readable /tmp here")
		}
		old := geteuid
		geteuid = func() int { return 0 } // /tmp is root's: the owner check passes
		defer func() { geteuid = old }()
		if err := closeDir("/tmp/."); err == nil || !strings.Contains(err.Error(), "chmod go-rwx /tmp/.") {
			t.Errorf("got %v, want a refusal with the chmod to run", err)
		}
	})
}
