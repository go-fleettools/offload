// Not built on windows: the agent is a stub there (sys_windows.go), and these
// tests drive the real agent with POSIX file modes, locks and shell scripts.

//go:build !windows

package agent

import (
	"context"
	"crypto/rand"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/go-fleettools/offload/internal/wire"
)

func TestGCTrimsModuleAndFuzzCaches(t *testing.T) {
	base := t.TempDir()
	now := time.Now()
	day := 24 * time.Hour
	blk := diskBlock(t)
	ten := make([]byte, blk) // one block: sizes are disk blocks
	old, mid, fresh := now.Add(-100*day), now.Add(-2*time.Hour), now.Add(-time.Hour)

	mod := filepath.Join(base, "gomod")
	for name, at := range map[string]time.Time{"old": old, "mid": mid, "new": fresh} {
		d := filepath.Join(mod, "example.com", name+"@v1.0.0") // GOMODCACHE is base/gomod itself
		write(t, filepath.Join(d, "a.go"), ten, at)
		if err := os.Chtimes(d, at, at); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(d, 0o555); err != nil { // the module cache is read-only
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(d, 0o700) })
	}
	write(t, filepath.Join(mod, "cache/download/example.com/old/@v/v1.zip"), []byte("zip"), old)
	fz := filepath.Join(base, "gocache", "fuzz")
	write(t, filepath.Join(fz, "p/FuzzA/old"), ten, old)
	write(t, filepath.Join(fz, "p/FuzzA/mid"), ten, mid)
	write(t, filepath.Join(fz, "p/FuzzA/new"), ten, fresh)
	write(t, filepath.Join(base, "gocache", "ab", "build-entry"), []byte("keep"), old) // the go command's own business

	p := GCPolicy{ObjectAge: 1000 * day, ObjectMax: 1 << 40, RunAge: day,
		ModAge: 60 * day, ModMax: int64(blk) * 3 / 2, FuzzAge: 30 * day, FuzzMax: int64(blk) * 3 / 2}
	if err := GC(base, now, p); err != nil {
		t.Fatal(err)
	}
	for rel, want := range map[string]bool{
		"gomod/example.com/old@v1.0.0":                   false, // age
		"gomod/example.com/mid@v1.0.0":                   false, // size: the older of the two left
		"gomod/example.com/new@v1.0.0":                   true,
		"gomod/cache/download/example.com/old/@v/v1.zip": false,
		"gocache/fuzz/p/FuzzA/old":                       false,
		"gocache/fuzz/p/FuzzA/mid":                       false,
		"gocache/fuzz/p/FuzzA/new":                       true,
		"gocache/ab/build-entry":                         true,
	} {
		if got := exists(filepath.Join(base, rel)); got != want {
			t.Errorf("%s kept = %v, want %v", rel, got, want)
		}
	}
}

// liveRunCache is a base whose module cache holds one module far past its age
// bound, and a policy that would trim it.
func liveRunCache(t *testing.T) (base, mod string, p GCPolicy) {
	t.Helper()
	base = t.TempDir()
	old := time.Now().Add(-100 * 24 * time.Hour)
	mod = filepath.Join(base, "gomod", "example.com", "m@v1.0.0")
	write(t, filepath.Join(mod, "a.go"), []byte("0123456789"), old)
	if err := os.Chtimes(mod, old, old); err != nil {
		t.Fatal(err)
	}
	return base, mod, GCPolicy{ObjectAge: 1000 * 24 * time.Hour, ObjectMax: 1 << 40, RunAge: 24 * time.Hour, ModAge: time.Hour}
}

func TestGCKeepsTheModulesOfALiveRun(t *testing.T) {
	cfg := fakeConfig(t)
	base, mod, p := liveRunCache(t)
	cfg.Base = base
	p.Quiesce = func(trim func() error) error { return whileIdle(&cfg, trim) }

	// A lease holds its cores from admission to the end of the run.
	lease, code, err := acquire(bounded(t), cfg, &wire.Hello{Cores: 1}, func(string) {})
	if err != nil {
		t.Fatalf("acquire: %d %v", code, err)
	}
	if err := GC(base, time.Now(), p); err != nil {
		t.Fatal(err)
	}
	if !exists(mod) {
		t.Fatal("GC trimmed a module while a run was live")
	}
	lease.release()
	if err := GC(base, time.Now(), p); err != nil {
		t.Fatal(err)
	}
	if exists(mod) {
		t.Fatal("GC did not trim once no run was live")
	}
}

func TestWhileIdleHoldsTheCoresAgainstANewRun(t *testing.T) {
	cfg := fakeConfig(t)
	cfg.Reserve = 0
	called := false
	err := whileIdle(&cfg, func() error {
		called = true
		// A run admitted during the trim must wait, not start on a cache being cut.
		h := &wire.Hello{Cores: 1}
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		if l, _, err := acquire(ctx, cfg, h, func(string) {}); err == nil {
			l.release()
			t.Error("a run was admitted during the trim")
		}
		return nil
	})
	if err != nil || !called {
		t.Fatalf("called=%v err=%v", called, err)
	}
	lease, code, err := acquire(bounded(t), cfg, &wire.Hello{Cores: 1}, func(string) {})
	if err != nil {
		t.Fatalf("cores still held after the trim: %d %v", code, err)
	}
	lease.release()
}

// An agent install (go install on the host) holds install.lock, not a core: a
// trim must not cut the module cache under it.
func TestWhileIdleSkipsWhileAnInstallHoldsItsLock(t *testing.T) {
	cfg := fakeConfig(t)
	cfg.Reserve = 0
	if err := os.MkdirAll(filepath.Join(cfg.Base, "locks"), 0o700); err != nil {
		t.Fatal(err)
	}
	inst, err := tryLock(filepath.Join(cfg.Base, "locks", installLockName))
	if err != nil || inst == nil {
		t.Fatalf("cannot hold the install lock: %v %v", inst, err)
	}
	ran := false
	if err := whileIdle(&cfg, func() error { ran = true; return nil }); err != nil || ran {
		t.Fatalf("the trim ran under an install: ran=%v err=%v", ran, err)
	}
	// The skip must not leave a core held: a run is still admitted.
	l, code, err := acquire(bounded(t), cfg, &wire.Hello{Cores: 1}, func(string) {})
	if err != nil {
		t.Fatalf("cores left locked by the skipped trim: %d %v", code, err)
	}
	l.release()
	inst.release()
	if err := whileIdle(&cfg, func() error { ran = true; return nil }); err != nil || !ran {
		t.Fatalf("the trim did not run once the install ended: ran=%v err=%v", ran, err)
	}
}

func TestWhileIdleSkipsWhenItCannotProveTheMachineIdle(t *testing.T) {
	ran := func() error { t.Error("the trim ran without proof that no run is live"); return nil }

	// The topology cannot be read: no core lock can be named.
	cfg := fakeConfig(t)
	cfg.Topology = nil
	cfg.SysCPU = filepath.Join(t.TempDir(), "missing")
	if err := whileIdle(&cfg, ran); err != nil {
		t.Errorf("an unreadable topology is a skip, not an error: %v", err)
	}

	// The admission lock cannot be taken (a directory sits where the file goes).
	cfg = fakeConfig(t)
	if err := os.MkdirAll(filepath.Join(cfg.Base, "locks", "admission.lock"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := whileIdle(&cfg, ran); err != nil {
		t.Errorf("an unusable admission lock is a skip, not an error: %v", err)
	}
}

func TestModUnitsAreModuleTreesAndCacheFiles(t *testing.T) {
	root := t.TempDir()
	at := time.Now()
	write(t, filepath.Join(root, "a.org/m@v1.0.0/sub/x@y/f.go"), []byte("1"), at) // nested @ is inside the unit
	write(t, filepath.Join(root, "b.org/n@v2.0.0/g.go"), []byte("22"), at)
	write(t, filepath.Join(root, "cache/download/a.org/m/@v/v1.zip"), []byte("z"), at)
	write(t, filepath.Join(root, "cache/vcs/abc"), []byte("v"), at)
	write(t, filepath.Join(root, "plain/dir/no-version.go"), []byte("p"), at) // not a module tree: left alone
	var got []string
	for _, u := range modUnits(root) {
		rel, _ := filepath.Rel(root, u.path)
		got = append(got, rel)
	}
	sort.Strings(got)
	want := []string{"a.org/m@v1.0.0", "b.org/n@v2.0.0", "cache/download/a.org/m/@v/v1.zip", "cache/vcs/abc"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("units = %v, want %v", got, want)
	}
	for _, u := range modUnits(root) {
		if filepath.Base(u.path) == "n@v2.0.0" && u.size != int64(diskBlock(t)) {
			t.Errorf("tree size = %d, want one block", u.size)
		}
	}
}

func TestTrimUnitsBoundsAreIndependent(t *testing.T) {
	now := time.Now()
	day := 24 * time.Hour
	mk := func(name string, age time.Duration) cacheUnit {
		p := filepath.Join(t.TempDir(), name)
		write(t, p, []byte("0123456789"), now.Add(-age))
		return cacheUnit{p, now.Add(-age), 10}
	}
	// Age only: a zero size bound deletes nothing young, however large the total.
	young, old := mk("young", day), mk("old", 90*day)
	if err := trimUnits([]cacheUnit{young, old}, now, 30*day, 0); err != nil {
		t.Fatal(err)
	}
	if !exists(young.path) || exists(old.path) {
		t.Errorf("age only: young kept = %v, old kept = %v", exists(young.path), exists(old.path))
	}
	// Size only: a zero age bound deletes nothing by age.
	a, b := mk("a", 90*day), mk("b", 80*day)
	if err := trimUnits([]cacheUnit{a, b}, now, 0, 10); err != nil {
		t.Fatal(err)
	}
	if exists(a.path) || !exists(b.path) {
		t.Errorf("size only: a kept = %v, b kept = %v", exists(a.path), exists(b.path))
	}
	// A total that fits removes nothing.
	c := mk("c", day)
	if err := trimUnits([]cacheUnit{c}, now, 0, 10); err != nil || !exists(c.path) {
		t.Errorf("fitting total: %v %v", err, exists(c.path))
	}
}

func TestTreeSizeOfAMissingRoot(t *testing.T) {
	size, mod := treeSize(filepath.Join(t.TempDir(), "absent"))
	if size != 0 || !mod.IsZero() {
		t.Errorf("treeSize(missing) = %d, %v", size, mod)
	}
}

// assertNoPanic turns a crash into an assertion failure naming the walk.
func assertNoPanic(t *testing.T, what string, f func()) {
	t.Helper()
	defer func() {
		if r := recover(); r != nil {
			t.Errorf("%s panicked on a missing root: %v", what, r)
		}
	}()
	f()
}

func TestWalksOfAMissingRootYieldNothing(t *testing.T) {
	absent := filepath.Join(t.TempDir(), "absent")
	assertNoPanic(t, "treeSize", func() {
		if s, m := treeSize(absent); s != 0 || !m.IsZero() {
			t.Errorf("treeSize = %d, %v", s, m)
		}
	})
	assertNoPanic(t, "fileUnits", func() {
		if us := fileUnits(absent); len(us) != 0 {
			t.Errorf("fileUnits = %v", us)
		}
	})
	assertNoPanic(t, "modUnits", func() {
		if us := modUnits(absent); len(us) != 0 {
			t.Errorf("modUnits = %v", us)
		}
	})
}

func TestDefaultGCBoundsTheCaches(t *testing.T) {
	d := DefaultGC
	if d.ModMax != DefaultModMax || d.FuzzMax != DefaultFuzzMax || d.ModAge != DefaultModAge || d.FuzzAge != DefaultFuzzAge ||
		d.ModMax <= 0 || d.FuzzMax <= 0 || d.ModAge <= 0 || d.FuzzAge <= 0 {
		t.Errorf("the agent's policy leaves a cache unbounded: %+v", d)
	}
}

// diskBlock is what a one-byte file costs on this file system (treeSize counts
// allocated blocks): the unit the size-cap tests are written in.
func diskBlock(t *testing.T) int {
	t.Helper()
	d := t.TempDir()
	if err := os.WriteFile(filepath.Join(d, "f"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	n, _ := treeSize(d)
	if n <= 0 {
		t.Fatal("a one-byte file occupies no block")
	}
	return int(n)
}

// incompressible is n random bytes, for a test that counts disk blocks: a
// file of zeros occupies almost none on a compressing file system.
func incompressible(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

// settledSize is treeSize(dir) once every file below it, of incompressible
// content, occupies at least its length. ZFS reports the blocks of a new file
// only after its transaction group commits, about 5 s later, fsync or not;
// other file systems answer at once.
func settledSize(t *testing.T, dir string) int64 {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		for {
			fi, err := os.Lstat(p)
			if err != nil {
				return err
			}
			n, _, _ := fileUsage(fi)
			if n >= fi.Size() {
				return nil
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s occupies %d bytes after a minute, its length is %d", p, n, fi.Size())
			}
			time.Sleep(50 * time.Millisecond)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	n, _ := treeSize(dir)
	return n
}
