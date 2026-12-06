//go:build !windows

package agent

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// badLocks plants, under dir, every kind of path that is not a lock file: a
// symlink to a real file, a dangling symlink, a FIFO, a hard-linked file and a
// directory. It returns name -> path and the victim the links lead to.
func badLocks(t *testing.T, dir string) (map[string]string, string) {
	t.Helper()
	victim := filepath.Join(dir, "victim")
	if err := os.WriteFile(victim, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	m := map[string]string{
		"symlink":  filepath.Join(dir, "sym.lock"),
		"dangling": filepath.Join(dir, "dangling.lock"),
		"fifo":     filepath.Join(dir, "fifo.lock"),
		"hardlink": filepath.Join(dir, "hard.lock"),
		"dir":      filepath.Join(dir, "dir.lock"),
	}
	if err := os.Symlink(victim, m["symlink"]); err != nil {
		t.Skip(err)
	}
	if err := os.Symlink(filepath.Join(dir, "nowhere"), m["dangling"]); err != nil {
		t.Fatal(err)
	}
	if err := mkfifo(m["fifo"]); err != nil {
		t.Skip(err)
	}
	if err := os.Link(victim, m["hardlink"]); err != nil {
		t.Skip(err)
	}
	if err := os.Mkdir(m["dir"], 0o700); err != nil {
		t.Fatal(err)
	}
	return m, victim
}

// tryLock never locks, creates or writes through anything but a plain
// one-link regular file, and leaves what a bad path leads to alone. Each kind
// goes red when its check is removed from safeOpen (O_NOFOLLOW, the regular
// file test, the link count).
func TestTryLockRefusesWhatIsNotAPlainLockFile(t *testing.T) {
	dir := t.TempDir()
	bad, victim := badLocks(t, dir)
	for name, p := range bad {
		l, err := tryLock(p)
		if err == nil || l != nil {
			l.release()
			t.Errorf("%s: tryLock returned %v, %v; a file that is not a plain lock must be refused", name, l, err)
		}
	}
	// the victim of the symlink and the hard link: untouched and still two links
	if fi, err := os.Stat(victim); err != nil || fi.Size() != 4 || fi.Mode().Perm() != 0o644 {
		t.Errorf("the victim was touched: %v %v", fi, err)
	}
	// the dangling link is not created through
	if _, err := os.Lstat(filepath.Join(dir, "nowhere")); err == nil {
		t.Error("tryLock created the target of a dangling symlink")
	}
}

// A trim never runs over an install.lock that is not a plain one-link file: the
// install would replace it (new inode) and the two would not exclude each other.
// Each case goes red when tryLock stops refusing that kind.
func TestWhileIdleSkipsOverABadInstallLock(t *testing.T) {
	for _, kind := range []string{"symlink", "dangling", "fifo", "hardlink", "dir"} {
		cfg := fakeConfig(t)
		cfg.Reserve = 0
		locks := filepath.Join(cfg.Base, "locks")
		if err := os.MkdirAll(locks, 0o700); err != nil {
			t.Fatal(err)
		}
		bad, _ := badLocks(t, t.TempDir())
		if err := os.Rename(bad[kind], filepath.Join(locks, installLockName)); err != nil {
			// a hard link or symlink moved across devices: recreate it in place
			t.Skip(err)
		}
		ran := false
		if err := whileIdle(&cfg, func() error { ran = true; return nil }); err != nil || ran {
			t.Errorf("%s: the trim ran over a bad install lock: ran=%v err=%v", kind, ran, err)
		}
	}
}

func TestTryLockCreatesAndLocksAPlainFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "new.lock")
	l, err := tryLock(p)
	if err != nil || l == nil {
		t.Fatalf("%v %v", l, err)
	}
	defer l.release()
	fi, err := os.Lstat(p)
	if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o600 {
		t.Fatalf("%v %v", fi, err)
	}
	// held: a second take answers (nil, nil), not an error
	if l2, err := tryLock(p); l2 != nil || err != nil {
		t.Errorf("a held lock must answer (nil, nil), got %v %v", l2, err)
	}
}

func TestOpenReadRefusesWhatIsNotARegularFile(t *testing.T) {
	bad, _ := badLocks(t, t.TempDir())
	for _, name := range []string{"symlink", "dangling", "fifo", "dir"} {
		f, err := openRead(bad[name])
		if err == nil {
			f.Close()
			t.Errorf("%s: openRead opened it", name)
		}
	}
	// a hard-linked file is an ordinary readable file
	f, err := openRead(bad["hardlink"])
	if err != nil {
		t.Fatalf("hardlink: %v", err)
	}
	f.Close()
}

// A descriptor that cannot be judged is refused and closed, never returned.
func TestSafeOpenRefusesWhenFstatFails(t *testing.T) {
	p := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	boom := errors.New("fstat failed")
	old := fstat
	// a usable FileInfo with the error: ignoring the error would hand back the file
	fstat = func(f *os.File) (os.FileInfo, error) { fi, _ := f.Stat(); return fi, boom }
	defer func() { fstat = old }()
	for name, open := range map[string]func(string) (*os.File, error){
		"openRead": openRead, "openLockFile": openLockFile, "createLockFile": createLockFile,
	} {
		if f, err := open(p); !errors.Is(err, boom) || f != nil {
			t.Errorf("%s: %v %v; a descriptor that cannot be judged must be refused", name, f, err)
		}
	}
	if f, fi, err := openReadInfo(p); !errors.Is(err, boom) || f != nil || fi != nil {
		t.Errorf("openReadInfo: %v %v %v", f, fi, err)
	}
}

func TestOpenDirRefusesWhatIsNotADirectory(t *testing.T) {
	bad, _ := badLocks(t, t.TempDir())
	for _, name := range []string{"symlink", "dangling", "fifo", "hardlink"} {
		f, err := openDir(bad[name])
		if err == nil {
			f.Close()
			t.Errorf("%s: openDir opened it", name)
			continue
		}
		if !notADir(err) && name != "dangling" {
			t.Errorf("%s: %v is not reported as notADir", name, err)
		}
	}
	f, err := openDir(bad["dir"])
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	if _, err := openDir(filepath.Join(t.TempDir(), "missing")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a missing directory: %v", err)
	}
}

// within runs f and fails the test, without waiting for the test binary's own
// timeout, when it has not returned after five seconds (a blocked open of a FIFO).
func within(t *testing.T, what string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); f() }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s did not return within 5 s: it blocked on a FIFO", what)
	}
}

// A read-only open of a FIFO with no writer blocks unless O_NONBLOCK is set;
// the gc stamp, written while gc.lock is held, must not hang maybeGC either.
// Removing O_NONBLOCK from safeOpenInfo, or going back to os.WriteFile for the
// stamp, fails here in five seconds.
func TestNothingBlocksOnAFifo(t *testing.T) {
	dir := t.TempDir()
	bad, _ := badLocks(t, dir)
	within(t, "openRead", func() {
		if f, err := openRead(bad["fifo"]); err == nil {
			f.Close()
			t.Error("openRead opened a FIFO")
		}
	})
	within(t, "openReadInfo", func() {
		if f, _, err := openReadInfo(bad["fifo"]); err == nil {
			f.Close()
			t.Error("openReadInfo opened a FIFO")
		}
	})
	within(t, "readSmallFile", func() {
		if _, err := readSmallFile(bad["fifo"]); err == nil {
			t.Error("readSmallFile read a FIFO")
		}
	})
	base := t.TempDir()
	stamp := filepath.Join(base, "gc.stamp")
	if err := mkfifo(stamp); err != nil {
		t.Skip(err)
	}
	old := time.Now().Add(-3 * time.Hour)
	if err := os.Chtimes(stamp, old, old); err != nil {
		t.Fatal(err)
	}
	within(t, "maybeGC over a FIFO gc.stamp", func() {
		maybeGC(base, func(func() error) error { return nil })
	})
	if fi, err := os.Lstat(stamp); err != nil || fi.Mode()&os.ModeNamedPipe == 0 {
		t.Errorf("the FIFO was replaced: %v %v", fi, err)
	}
}

// The stamp is renewed (its modification time moves) and created when missing.
func TestTouchStampRenewsAndCreates(t *testing.T) {
	p := filepath.Join(t.TempDir(), "gc.stamp")
	if err := touchStamp(p); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Lstat(p)
	if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o600 {
		t.Fatalf("%v %v", fi, err)
	}
	old := time.Now().Add(-3 * time.Hour)
	if err := os.Chtimes(p, old, old); err != nil {
		t.Fatal(err)
	}
	if err := touchStamp(p); err != nil {
		t.Fatal(err)
	}
	fi, err = os.Stat(p)
	if err != nil || time.Since(fi.ModTime()) > time.Minute {
		t.Errorf("the stamp was not renewed: %v %v", fi, err)
	}
}

// A stamp that is not a plain file is refused with the safeOpen refusal itself
// (not a later error on a nil file), and a walk's SkipDir and SkipAll end it
// without an error wherever they come from.
func TestTouchStampRefusalAndWalkSkips(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(dir, "l")
	if err := os.Symlink(filepath.Join(dir, "target"), link); err != nil {
		t.Skip(err)
	}
	if err := touchStamp(link); err == nil || errors.Is(err, os.ErrInvalid) {
		t.Errorf("a symlink stamp: %v, want the open's own refusal (not an error on a nil file)", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, "target")); err == nil {
		t.Error("the stamp was written through a symlink")
	}
	file := filepath.Join(dir, "f")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, skip := range []error{filepath.SkipDir, filepath.SkipAll} {
		for _, root := range []string{file, dir} {
			if err := safeWalk(root, func(string, fs.DirEntry, error) error { return skip }); err != nil {
				t.Errorf("safeWalk(%s) returning %v gave %v, want nil", root, skip, err)
			}
		}
	}
}

// A lock file owned by another user is refused by every lock open; reading is
// not an ownership matter (a /proc or /sys file is root's).
func TestSafeOpenRefusesALockOwnedByAnotherUser(t *testing.T) {
	p := filepath.Join(t.TempDir(), "x.lock")
	if err := os.WriteFile(p, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	old := geteuid
	geteuid = func() int { return os.Geteuid() + 1 }
	defer func() { geteuid = old }()
	for name, open := range map[string]func(string) (*os.File, error){
		"openLockFile": openLockFile, "createLockFile": createLockFile,
	} {
		if f, err := open(p); !errors.Is(err, errNotSafe) || f != nil {
			t.Errorf("%s: %v %v; a lock of another user must be refused", name, f, err)
		}
	}
	if l, err := tryLock(p); l != nil || err == nil {
		t.Errorf("tryLock: %v %v", l, err)
	}
	f, err := openRead(p)
	if err != nil {
		t.Fatalf("openRead must not check the owner: %v", err)
	}
	f.Close()
}

// safeReadDir and safeWalk refuse a symlink in place of a directory, and the
// walk lists what the standard one would.
func TestSafeWalkAndReadDir(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "a", "b"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"a/x", "a/b/y", "z"} {
		if err := os.WriteFile(filepath.Join(dir, f), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	other := t.TempDir()
	if err := os.WriteFile(filepath.Join(other, "secret"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, filepath.Join(dir, "link")); err != nil {
		t.Skip(err)
	}
	var got, want []string
	if err := safeWalk(dir, func(p string, d fs.DirEntry, err error) error {
		got = append(got, p+"|"+d.Type().String())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		want = append(want, p+"|"+d.Type().String())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("safeWalk\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if _, err := safeReadDir(filepath.Join(dir, "link")); err == nil {
		t.Error("safeReadDir followed a symlink")
	}
	// SkipDir skips a directory, SkipAll stops the walk
	var seen []string
	_ = safeWalk(dir, func(p string, d fs.DirEntry, err error) error {
		seen = append(seen, filepath.Base(p))
		if d.Name() == "a" {
			return filepath.SkipDir
		}
		return nil
	})
	for _, n := range seen {
		if n == "x" || n == "y" {
			t.Errorf("SkipDir did not skip: %v", seen)
		}
	}
	n := 0
	_ = safeWalk(dir, func(string, fs.DirEntry, error) error { n++; return filepath.SkipAll })
	if n != 1 {
		t.Errorf("SkipAll visited %d entries", n)
	}
	// a root that is missing reaches the callback with the error
	var gotErr error
	_ = safeWalk(filepath.Join(dir, "missing"), func(p string, d fs.DirEntry, err error) error { gotErr = err; return err })
	if !errors.Is(gotErr, fs.ErrNotExist) {
		t.Errorf("missing root: %v", gotErr)
	}
}
