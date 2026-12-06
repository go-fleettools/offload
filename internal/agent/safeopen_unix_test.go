//go:build !windows

package agent

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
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

// The agent opens a path it did not create through safeopen_*.go and nowhere
// else: a plain os.Open follows a symlink and blocks on a FIFO.
func TestOnlySafeOpenOpensPaths(t *testing.T) {
	ents, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		n := e.Name()
		if !strings.HasSuffix(n, ".go") || strings.HasSuffix(n, "_test.go") || strings.HasPrefix(n, "safeopen_") {
			continue
		}
		src, err := os.ReadFile(n)
		if err != nil {
			t.Fatal(err)
		}
		if hits := rawOpens(t, n, src); len(hits) > 0 {
			t.Errorf("%s opens a path outside safeOpen: %s", n, strings.Join(hits, ", "))
		}
	}
}

// The control: the scan does find a reintroduced open (red if rawOpens misses
// one of the spellings).
func TestRawOpensFindsEveryOpen(t *testing.T) {
	src := []byte(`package agent
import ("os"; "syscall")
func f() {
	os.Open("a")
	os.OpenFile("b", 0, 0)
	syscall.Open("c", 0, 0)
	unix.Open("d", 0, 0)
	os.ReadFile("fine")
	os.Create("fine")
}
`)
	got := rawOpens(t, "x.go", src)
	if len(got) != 4 {
		t.Fatalf("found %v, want the four opens", got)
	}
}

func rawOpens(t *testing.T, name string, src []byte) []string {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, name, src, 0)
	if err != nil {
		t.Fatal(err)
	}
	var hits []string
	ast.Inspect(f, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		pkg, ok := sel.X.(*ast.Ident)
		if !ok {
			return true
		}
		switch pkg.Name + "." + sel.Sel.Name {
		case "os.Open", "os.OpenFile", "syscall.Open", "unix.Open":
			hits = append(hits, fset.Position(call.Pos()).String())
		}
		return true
	})
	return hits
}
