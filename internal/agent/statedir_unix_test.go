//go:build !windows

package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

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
// under umask 002 stayed writable by the group: a run takes that write away,
// from the base and from runs/, and keeps every other bit.
func TestServeTakesWriteAwayFromTheStateDirectories(t *testing.T) {
	for _, c := range []struct{ before, after os.FileMode }{
		{0o775, 0o755},
		{0o777, 0o755},
		{0o720, 0o700},
		{0o702, 0o700},
		{0o775 | os.ModeSetgid, 0o755 | os.ModeSetgid},
		{0o755, 0o755},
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

// A writable state directory the agent cannot close is refused: here it is
// reached through a symlink, which the agent never chmods through.
func TestServeRefusesAWritableStateDirectoryItCannotClose(t *testing.T) {
	t.Run("base", func(t *testing.T) {
		cfg := serveCfg(t, "")
		real := filepath.Join(t.TempDir(), "real")
		mkdirMode(t, real, 0o775)
		cfg.Base = filepath.Join(t.TempDir(), "state")
		if err := os.Symlink(real, cfg.Base); err != nil {
			t.Skip(err)
		}
		serveBytes(t, cfg, hellos(t, execHello())).refusal(t, wire.CodeProtocol, "chmod go-w "+cfg.Base)
		if got := modeOf(t, real); got != 0o775 {
			t.Errorf("the target of the link was chmod'ed to %v", got)
		}
	})
	t.Run("runs", func(t *testing.T) {
		cfg := serveCfg(t, "")
		real := filepath.Join(t.TempDir(), "real")
		mkdirMode(t, real, 0o775)
		mkdirMode(t, cfg.Base, 0o700)
		runs := filepath.Join(cfg.Base, "runs")
		if err := os.Symlink(real, runs); err != nil {
			t.Skip(err)
		}
		f := script("true")
		serveLiveUpload(t, cfg, execHello(f), f).refusal(t, wire.CodeProtocol, "chmod go-w "+runs)
	})
	// a link to a directory nobody else can write to is the user's own layout
	t.Run("a link to a closed directory is accepted", func(t *testing.T) {
		cfg := serveCfg(t, "")
		real := filepath.Join(t.TempDir(), "real")
		mkdirMode(t, real, 0o755)
		cfg.Base = filepath.Join(t.TempDir(), "state")
		if err := os.Symlink(real, cfg.Base); err != nil {
			t.Skip(err)
		}
		f := script("true")
		if e := serveLiveUpload(t, cfg, execHello(f), f).exit(t); e.Code != 0 {
			t.Fatalf("%+v", e)
		}
	})
}

// A directory that cannot be read gives the caller the Stat error: the agent
// reports it to its client, where a crash would only drop the connection.
func TestCloseDirReturnsTheStatError(t *testing.T) {
	defer func() {
		if r := recover(); r != nil {
			t.Errorf("a missing directory made closeDir panic (%v), want the Stat error", r)
		}
	}()
	if err := closeDir(filepath.Join(t.TempDir(), "none")); !os.IsNotExist(err) {
		t.Errorf("a missing directory gave %v, want the Stat error", err)
	}
}

func TestCloseDirRefusesADirectoryItCannotChmod(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root may chmod any directory")
	}
	// /tmp is world-writable and root's: the chmod itself fails
	fi, err := os.Stat("/tmp/.")
	if err != nil || fi.Mode().Perm()&0o002 == 0 {
		t.Skip("no world-writable /tmp here")
	}
	if err := closeDir("/tmp/."); err == nil || !strings.Contains(err.Error(), "chmod go-w") {
		t.Errorf("another user's writable directory gave %v, want a refusal", err)
	}
}
