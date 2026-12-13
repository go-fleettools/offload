//go:build !windows

package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-fleettools/offload/internal/wire"
)

// The locks directory is judged by what is unsafe (a stranger's, a symlink, a file,
// writable by group or others), not by an exact mode: a v0.2.1 host has 0755.
func TestCheckLocksDir(t *testing.T) {
	cases := []struct {
		name string
		mode os.FileMode
		want string // "" accepted, else a word of the refusal
	}{
		{"0700", 0o700, ""},
		{"0755 left by v0.2.1", 0o755, ""},
		{"0750", 0o750, ""},
		{"0711", 0o711, ""},
		{"setgid 02700", 0o700 | os.ModeSetgid, ""},
		{"setgid 02755", 0o755 | os.ModeSetgid, ""},
		{"own group writable 0775 (v0.2.1 under umask 002)", 0o775, ""},
		{"own group writable 0770", 0o770, ""},
		{"own group writable 0720", 0o720, ""},
		{"others writable 0702", 0o702, "chmod go-w"},
		{"world writable 0777", 0o777, "chmod go-w"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := filepath.Join(t.TempDir(), "locks")
			if err := os.Mkdir(d, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(d, c.mode); err != nil {
				t.Fatal(err)
			}
			err := CheckLocksDir(d)
			switch {
			case c.want == "" && err != nil:
				t.Errorf("refused: %v", err)
			case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
				t.Errorf("got %v, want a refusal naming %q", err, c.want)
			}
			if err != nil && strings.Contains(err.Error(), "remove it by hand") {
				t.Errorf("the message advises removing the lock directory: %v", err)
			}
		})
	}

	t.Run("a symlink", func(t *testing.T) {
		root := t.TempDir()
		if err := os.Mkdir(filepath.Join(root, "real"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("real", filepath.Join(root, "locks")); err != nil {
			t.Skip(err)
		}
		if err := CheckLocksDir(filepath.Join(root, "locks")); err == nil {
			t.Error("a symlinked locks directory was accepted")
		}
	})
	t.Run("a file", func(t *testing.T) {
		f := filepath.Join(t.TempDir(), "locks")
		if err := os.WriteFile(f, nil, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := CheckLocksDir(f); err == nil {
			t.Error("a file was accepted as the locks directory")
		}
	})
	t.Run("another owner", func(t *testing.T) {
		d := filepath.Join(t.TempDir(), "locks")
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
		old := geteuid
		geteuid = func() int { return os.Geteuid() + 1 }
		defer func() { geteuid = old }()
		err := CheckLocksDir(d)
		if err == nil || !strings.Contains(err.Error(), "not owned") {
			t.Errorf("got %v, want the ownership refusal", err)
		}
	})
	t.Run("group writable, group not the caller's", func(t *testing.T) {
		for _, mode := range []os.FileMode{0o775, 0o770, 0o720} {
			d := filepath.Join(t.TempDir(), "locks")
			if err := os.Mkdir(d, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(d, mode); err != nil {
				t.Fatal(err)
			}
			old := getegid
			getegid = func() int { return os.Getegid() + 1 }
			err := CheckLocksDir(d)
			getegid = old
			if err == nil || !strings.Contains(err.Error(), "chmod go-w") {
				t.Errorf("mode %04o of a foreign group: got %v, want a refusal", mode, err)
			}
		}
	})
	t.Run("other-write is refused even in the caller's group", func(t *testing.T) {
		d := filepath.Join(t.TempDir(), "locks")
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(d, 0o777); err != nil {
			t.Fatal(err)
		}
		if err := CheckLocksDir(d); err == nil {
			t.Error("a world-writable directory was accepted")
		}
	})
	t.Run("missing", func(t *testing.T) {
		// a guard that is lost would dereference a nil FileInfo: report that as a
		// failed assertion, not as a crash of the whole suite
		defer func() {
			if r := recover(); r != nil {
				t.Errorf("CheckLocksDir on a missing path panicked: %v", r)
			}
		}()
		err := CheckLocksDir(filepath.Join(t.TempDir(), "none"))
		if err == nil {
			t.Fatal("a missing directory was accepted")
		}
		if !os.IsNotExist(err) {
			t.Errorf("a missing directory gave %v, want the Lstat error itself", err)
		}
	})
}

// The three places that create the directory refuse a writable one: acquire says
// why, whileIdle skips its work, status says so.
func TestLocksDirIsCheckedWhereItIsUsed(t *testing.T) {
	cfg := fakeConfig(t)
	cfg.Reserve = 0
	locks := filepath.Join(cfg.Base, "locks")
	if err := os.MkdirAll(locks, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locks, 0o777); err != nil {
		t.Fatal(err)
	}
	ran := false
	if err := whileIdle(&cfg, func() error { ran = true; return nil }); err != nil || ran {
		t.Errorf("whileIdle ran its work in a world-writable locks directory (ran=%v err=%v)", ran, err)
	}
	if s := statusText(cfg); !strings.Contains(s, "chmod go-w") {
		t.Errorf("status does not say why: %q", s)
	}
	l, code, err := acquire(bounded(t), cfg, hello(1), func(string) {})
	if l != nil || err == nil || code != wire.CodeProtocol || !strings.Contains(err.Error(), "chmod go-w") {
		t.Errorf("acquire took a lease in a world-writable locks directory (code=%d err=%v)", code, err)
	}
	// and accepts it once chmod'ed, so the refusals above were about the mode
	if err := os.Chmod(locks, 0o755); err != nil {
		t.Fatal(err)
	}
	if l, _, err := acquire(bounded(t), cfg, hello(1), func(string) {}); err != nil {
		t.Errorf("acquire refused a 0755 locks directory: %v", err)
	} else {
		l.release()
	}
	if err := whileIdle(&cfg, func() error { ran = true; return nil }); err != nil || !ran {
		t.Errorf("whileIdle refused a 0755 locks directory (ran=%v err=%v)", ran, err)
	}
}
