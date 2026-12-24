// Not built on windows: the agent is a stub there (sys_windows.go), and these
// tests drive the real agent with POSIX file modes, locks and shell scripts.

//go:build !windows

package agent

// Tests that pin the refusal guards of this package: each asserts the
// observable on both sides of a guard, and error propagation is checked with
// a dependency that fails with a specific error.

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/iotest"
	"time"

	"github.com/go-fleettools/offload/internal/tree"
	"github.com/go-fleettools/offload/internal/wire"
)

var errBoom = errors.New("boom")

func notRoot(t *testing.T) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root ignores file permissions")
	}
}

// failWriter accepts n writes and fails every later one with errBoom.
type failWriter struct{ n, calls int }

func (w *failWriter) Write(p []byte) (int, error) {
	w.calls++
	if w.calls > w.n {
		return 0, errBoom
	}
	return len(p), nil
}

func hashOf(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func chmod(t *testing.T, p string, m os.FileMode) {
	t.Helper()
	if err := os.Chmod(p, m); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(p, 0o700) })
}

func write(t *testing.T, p string, data []byte, mod time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if !mod.IsZero() {
		if err := os.Chtimes(p, mod, mod); err != nil {
			t.Fatal(err)
		}
	}
}

func exists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

func names(t *testing.T, dir string) []string {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range ents {
		out = append(out, e.Name())
	}
	return out
}

// ---- store ----

// flaky wraps a real temporary file and makes Write or Close fail.
type flaky struct {
	tempFile
	werr, cerr error
}

func (f flaky) Write(p []byte) (int, error) {
	if f.werr != nil {
		return 0, f.werr
	}
	return f.tempFile.Write(p)
}

func (f flaky) Close() error {
	err := f.tempFile.Close()
	if f.cerr != nil {
		return f.cerr
	}
	return err
}

func withTemp(t *testing.T, werr, cerr error) {
	t.Helper()
	old := createTemp
	t.Cleanup(func() { createTemp = old })
	createTemp = func(dir, pat string) (tempFile, error) {
		f, err := old(dir, pat)
		if err != nil {
			return nil, err
		}
		return flaky{f, werr, cerr}, nil
	}
}

func TestStorePutRoundTrip(t *testing.T) {
	s := store{t.TempDir()}
	data := []byte("hello")
	h := hashOf(data)
	if s.has(h) {
		t.Fatal("has before put")
	}
	if err := s.put(h, data); err != nil {
		t.Fatal(err)
	}
	if !s.has(h) {
		t.Fatal("not has after put")
	}
	if b, err := os.ReadFile(s.path(h)); err != nil || string(b) != "hello" {
		t.Fatalf("%q %v", b, err)
	}
	if got := names(t, filepath.Dir(s.path(h))); len(got) != 1 {
		t.Fatalf("leftovers %v", got)
	}
	if err := s.put(hashOf([]byte("x")), data); err == nil || !strings.Contains(err.Error(), "does not match its hash") {
		t.Fatalf("lying hash: %v", err)
	}
}

func TestStoreHasRefusesDirectory(t *testing.T) {
	s := store{t.TempDir()}
	h := hashOf([]byte("d"))
	if err := os.MkdirAll(s.path(h), 0o700); err != nil {
		t.Fatal(err)
	}
	if s.has(h) {
		t.Fatal("a directory is not an object")
	}
}

func TestStorePutDirectoryErrors(t *testing.T) {
	notRoot(t)
	data := []byte("hello")
	h := hashOf(data)

	dir := t.TempDir()
	chmod(t, dir, 0o500)
	if err := (store{dir}).put(h, data); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("read-only store: %v", err)
	}

	dir2 := t.TempDir()
	objects := filepath.Join(dir2, "objects")
	if err := os.Mkdir(objects, 0o700); err != nil {
		t.Fatal(err)
	}
	chmod(t, objects, 0o500)
	if err := (store{dir2}).put(h, data); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("read-only objects: %v", err)
	}

	dir3 := t.TempDir()
	s3 := store{dir3}
	if err := os.MkdirAll(filepath.Dir(s3.path(h)), 0o700); err != nil {
		t.Fatal(err)
	}
	chmod(t, filepath.Dir(s3.path(h)), 0o500)
	if err := s3.put(h, data); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("read-only shard: %v", err)
	}
}

func TestStorePutTempFileErrors(t *testing.T) {
	data := []byte("hello")
	h := hashOf(data)
	errClose := errors.New("close failed")

	check := func(name string, werr, cerr error, want ...error) {
		t.Run(name, func(t *testing.T) {
			withTemp(t, werr, cerr)
			s := store{t.TempDir()}
			err := s.put(h, data)
			if err == nil {
				t.Fatal("no error")
			}
			for _, w := range want {
				if !errors.Is(err, w) {
					t.Errorf("%v does not wrap %v", err, w)
				}
			}
			if s.has(h) {
				t.Error("object stored despite the error")
			}
			if got := names(t, filepath.Dir(s.path(h))); len(got) != 0 {
				t.Errorf("leftover temp files %v", got)
			}
		})
	}
	check("write", errBoom, nil, errBoom)
	check("close", nil, errClose, errClose)
	check("both", errBoom, errClose, errBoom, errClose)

	t.Run("create", func(t *testing.T) {
		old := createTemp
		t.Cleanup(func() { createTemp = old })
		createTemp = func(string, string) (tempFile, error) { return nil, errBoom }
		if err := (store{t.TempDir()}).put(h, data); !errors.Is(err, errBoom) {
			t.Fatalf("%v", err)
		}
	})
}

func TestStorePutRenameError(t *testing.T) {
	data := []byte("hello")
	h := hashOf(data)
	s := store{t.TempDir()}
	if err := os.MkdirAll(filepath.Join(s.path(h), "occupied"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := s.put(h, data); err == nil {
		t.Fatal("renaming over a non-empty directory succeeded")
	}
	for _, n := range names(t, filepath.Dir(s.path(h))) {
		if strings.HasPrefix(n, ".part") {
			t.Errorf("temporary file %s left behind", n)
		}
	}
}

func TestMaterialize(t *testing.T) {
	s := store{t.TempDir()}
	data := []byte("abc")
	h := hashOf(data)
	if err := s.put(h, data); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(s.path(h), old, old); err != nil {
		t.Fatal(err)
	}
	dest := t.TempDir()
	e := func(p string, size int64) []byte { return nil }
	_ = e
	m := []wire.Entry{{Path: "d/x", Mode: 0o755, Size: 3, Hash: h}, {Path: "y", Mode: 0o644, Size: 3, Hash: h}}
	if err := s.materialize(m, dest); err != nil {
		t.Fatal(err)
	}
	for p, mode := range map[string]os.FileMode{"d/x": 0o755, "y": 0o644} {
		fi, err := os.Stat(filepath.Join(dest, p))
		if err != nil || fi.Mode().Perm() != mode || fi.Size() != 3 {
			t.Errorf("%s: %v %v", p, fi, err)
		}
	}
	fi, _ := os.Stat(s.path(h))
	if time.Since(fi.ModTime()) > time.Hour {
		t.Error("a used object must be touched so that GC keeps it")
	}
}

func TestMaterializeErrors(t *testing.T) {
	data := []byte("abc")
	h := hashOf(data)

	t.Run("missing object", func(t *testing.T) {
		s := store{t.TempDir()}
		err := s.materialize([]wire.Entry{{Path: "a", Mode: 0o644, Size: 3, Hash: h}}, t.TempDir())
		if !errors.Is(err, fs.ErrNotExist) || !strings.HasPrefix(err.Error(), "object for a: ") {
			t.Fatalf("%v", err)
		}
	})
	t.Run("unusable destination", func(t *testing.T) {
		s := store{t.TempDir()}
		if err := s.put(h, data); err != nil {
			t.Fatal(err)
		}
		dest := t.TempDir()
		write(t, filepath.Join(dest, "a"), []byte("file"), time.Time{})
		err := s.materialize([]wire.Entry{{Path: "a/b", Mode: 0o644, Size: 3, Hash: h}}, dest)
		if !errors.Is(err, tree.ErrPath) {
			t.Fatalf("want the SafeCreate refusal, got %v", err)
		}
	})
	t.Run("object is a directory", func(t *testing.T) {
		s := store{t.TempDir()}
		if err := os.MkdirAll(s.path(h), 0o700); err != nil {
			t.Fatal(err)
		}
		err := s.materialize([]wire.Entry{{Path: "a", Mode: 0o644, Size: 3, Hash: h}}, t.TempDir())
		if !errors.Is(err, errNotSafe) {
			t.Fatalf("%v", err)
		}
	})
	t.Run("size", func(t *testing.T) {
		s := store{t.TempDir()}
		for _, size := range []int64{2, 4} {
			// The refused object is dropped, so each size gets a fresh one.
			if err := s.put(h, data); err != nil {
				t.Fatal(err)
			}
			err := s.materialize([]wire.Entry{{Path: "a", Mode: 0o644, Size: size, Hash: h}}, t.TempDir())
			if err == nil || !strings.Contains(err.Error(), "object for a is 3 bytes, manifest says") {
				t.Fatalf("size %d: %v", size, err)
			}
		}
	})
}

func TestGCNothingToDo(t *testing.T) {
	if err := GC(t.TempDir(), time.Now(), DefaultGC); err != nil {
		t.Fatal(err)
	}
}

func TestGCRunsIsAFile(t *testing.T) {
	base := t.TempDir()
	write(t, filepath.Join(base, "runs"), nil, time.Time{})
	if err := GC(base, time.Now(), DefaultGC); err == nil {
		t.Fatal("an unreadable runs directory must be reported")
	}
}

func TestGCUnreadableShard(t *testing.T) {
	notRoot(t)
	base := t.TempDir()
	write(t, filepath.Join(base, "objects", "xx", "o"), []byte("1"), time.Time{})
	chmod(t, filepath.Join(base, "objects", "xx"), 0)
	if err := GC(base, time.Now(), DefaultGC); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("%v", err)
	}
}

func TestGCOldDirectoryIsNotAnObject(t *testing.T) {
	base := t.TempDir()
	obj := filepath.Join(base, "objects", "xx", "o")
	write(t, obj, []byte("1"), time.Time{})
	old := time.Now().Add(-90 * 24 * time.Hour)
	for _, d := range []string{filepath.Join(base, "objects", "xx"), filepath.Join(base, "objects")} {
		if err := os.Chtimes(d, old, old); err != nil {
			t.Fatal(err)
		}
	}
	if err := GC(base, time.Now(), DefaultGC); err != nil {
		t.Fatal(err)
	}
	if !exists(obj) {
		t.Fatal("a fresh object was removed")
	}
}

func TestGCAges(t *testing.T) {
	base := t.TempDir()
	now := time.Now()
	p := GCPolicy{ObjectAge: 30 * 24 * time.Hour, ObjectMax: 1 << 40, RunAge: 24 * time.Hour}
	type item struct {
		rel  string
		age  time.Duration
		kept bool
	}
	items := []item{
		{"objects/aa/old", p.ObjectAge + time.Second, false},
		{"objects/aa/edge", p.ObjectAge, true},
		{"objects/aa/.part-old", 2 * time.Hour, false},
		{"objects/aa/.part-edge", time.Hour, true},
		{"objects/aa/.part-new", 30 * time.Minute, true},
		{"objects/aa/.part", 2 * time.Hour, true},
		{"objects/aa/.parx-1", 2 * time.Hour, true},
		{"runs/oldrun/f", 0, false},
		{"runs/edgerun/f", 0, true},
		{"runs/newrun/f", 0, true},
	}
	for _, it := range items {
		write(t, filepath.Join(base, it.rel), []byte("x"), now.Add(-it.age))
	}
	for run, age := range map[string]time.Duration{"oldrun": p.RunAge + time.Second, "edgerun": p.RunAge, "newrun": time.Minute} {
		d := filepath.Join(base, "runs", run)
		if err := os.Chtimes(d, now.Add(-age), now.Add(-age)); err != nil {
			t.Fatal(err)
		}
	}
	if err := GC(base, now, p); err != nil {
		t.Fatal(err)
	}
	for _, it := range items {
		if got := exists(filepath.Join(base, it.rel)); got != it.kept {
			t.Errorf("%s kept = %v, want %v", it.rel, got, it.kept)
		}
	}
}

func TestGCObjectMax(t *testing.T) {
	for _, tc := range []struct {
		max  int64
		kept []bool // z1 (oldest), z2, z3
	}{
		{30, []bool{true, true, true}},
		{25, []bool{false, true, true}},
		{15, []bool{false, false, true}},
		{5, []bool{false, false, false}},
	} {
		base := t.TempDir()
		now := time.Now()
		for i, n := range []string{"c", "b", "a"} { // names run against the age order
			write(t, filepath.Join(base, "objects", "aa", n), []byte("0123456789"), now.Add(-time.Duration(3-i)*time.Hour))
		}
		if err := GC(base, now, GCPolicy{ObjectAge: 1000 * time.Hour, ObjectMax: tc.max, RunAge: time.Hour}); err != nil {
			t.Fatal(err)
		}
		for i, n := range []string{"c", "b", "a"} {
			if got := exists(filepath.Join(base, "objects", "aa", n)); got != tc.kept[i] {
				t.Errorf("max %d: %s kept = %v, want %v", tc.max, n, got, tc.kept[i])
			}
		}
	}
}

// ---- cores ----

func TestParseProcStatReadError(t *testing.T) {
	r := io.MultiReader(strings.NewReader("cpu0 1 2 3 4 5\n"), iotest.ErrReader(errBoom))
	if _, err := ParseProcStat(r); !errors.Is(err, errBoom) {
		t.Fatalf("%v", err)
	}
}

func TestReadTopologyGarbage(t *testing.T) {
	for _, bad := range []int{0, 1} {
		root := fakeSys(t, 2, func(i int) string {
			if i == bad {
				return "x"
			}
			return itoa(i)
		})
		if _, err := ReadTopology(root); err == nil || !strings.Contains(err.Error(), "cpulist") {
			t.Errorf("cpu%d garbage: %v", bad, err)
		}
	}
}

func TestParseLoad1Errors(t *testing.T) {
	if _, err := ParseLoad1(iotest.ErrReader(errBoom)); !errors.Is(err, errBoom) {
		t.Fatalf("%v", err)
	}
	for _, in := range []string{"", "  \n", "x 1 2"} {
		if v, err := ParseLoad1(strings.NewReader(in)); err == nil {
			t.Errorf("%q = %v", in, v)
		}
	}
}

func TestTryLockErrors(t *testing.T) {
	if k, err := tryLock(filepath.Join(t.TempDir(), "missing", "l")); !errors.Is(err, fs.ErrNotExist) || k != nil {
		t.Fatalf("%v %v", k, err)
	}
	k, err := tryLock(t.TempDir()) // a directory cannot be opened read-write
	if !errors.Is(err, syscall.EISDIR) || k != nil {
		t.Fatalf("%v %v", k, err)
	}
}

func TestIdleCoresGuards(t *testing.T) {
	topo := [][]int{{0, 4}, {1, 5}, {2, 6}}
	busy := map[int]float64{0: 0.1, 4: 0.2, 1: 0.05, 5: 0.05, 2: 0.25, 6: 0}
	got := idleCores(topo, []int{0, 1, 2}, busy, 0.25)
	if len(got) != 2 || got[0] != 1 || got[1] != 0 {
		t.Fatalf("%v", got)
	}
	if got := idleCores(topo, []int{0}, map[int]float64{0: 0}, 0.25); len(got) != 0 {
		t.Fatalf("an unsampled thread must not read as idle: %v", got)
	}
}

// ---- acquire ----

func busyStat(busy ...int) func() (map[int]CPUStat, error) {
	var tick atomic.Uint64
	return func() (map[int]CPUStat, error) {
		n := tick.Add(100)
		m := map[int]CPUStat{}
		for c := 0; c < 8; c++ {
			var b uint64
			for _, x := range busy {
				if x == c {
					b = n
				}
			}
			m[c] = CPUStat{Busy: b, Total: n}
		}
		return m, nil
	}
}

// failStat fails on the n-th call (1-based).
func failStat(n int32) func() (map[int]CPUStat, error) {
	var calls atomic.Int32
	return func() (map[int]CPUStat, error) {
		c := calls.Add(1)
		if c == n {
			return nil, errBoom
		}
		return map[int]CPUStat{0: {Busy: 0, Total: uint64(c) * 100}}, nil
	}
}

func allFree(t *testing.T, cfg Config) {
	t.Helper()
	for i := range cfg.Topology {
		k, err := tryLock(filepath.Join(cfg.Base, "locks", "core-"+itoa(i)+".lock"))
		if err != nil || k == nil {
			t.Fatalf("core %d lock left held: %v", i, err)
		}
		k.release()
	}
}

func TestSampleErrors(t *testing.T) {
	cfg := fakeConfig(t)
	cfg.Stat = nil
	cfg.ProcStat = filepath.Join(t.TempDir(), "missing")
	if _, err := cfg.sample(); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("%v", err)
	}
	p := filepath.Join(t.TempDir(), "stat")
	write(t, p, []byte(procStat), time.Time{})
	cfg.ProcStat = p
	m, err := cfg.sample()
	if err != nil || len(m) != 3 || m[0] != 1 {
		t.Fatalf("%v %v", m, err)
	}
	for _, n := range []int32{1, 2} {
		cfg.Stat = failStat(n)
		if _, err := cfg.sample(); !errors.Is(err, errBoom) {
			t.Errorf("call %d failing: %v", n, err)
		}
	}
}

func TestAcquireTopologyError(t *testing.T) {
	cfg := fakeConfig(t)
	cfg.Topology = nil
	cfg.SysCPU = t.TempDir()
	_, code, err := acquire(bounded(t), cfg, hello(1), func(string) {})
	if code != wire.CodeProtocol || !errors.Is(err, fs.ErrNotExist) || !strings.HasPrefix(err.Error(), "topology: ") {
		t.Fatalf("%d %v", code, err)
	}
}

func TestAcquireRequestBounds(t *testing.T) {
	cfg := fakeConfig(t)
	_, code, err := acquire(bounded(t), cfg, hello(4), func(string) {})
	want := "4 cores requested, at most 3 may be used (4 physical, 1 reserved, 0 avoided)"
	if code != wire.CodeRefused || err == nil || err.Error() != want {
		t.Fatalf("%d %v", code, err)
	}
	l, _, err := acquire(bounded(t), cfg, hello(3), func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	l.release()
	h := hello(3)
	h.Avoid = []int{0}
	_, code, err = acquire(bounded(t), cfg, h, func(string) {})
	want = "3 cores requested, at most 2 may be used (4 physical, 1 reserved, 1 avoided)"
	if code != wire.CodeRefused || err == nil || err.Error() != want {
		t.Fatalf("%d %v", code, err)
	}
}

func TestAcquireLocksDirectoryError(t *testing.T) {
	notRoot(t)
	cfg := fakeConfig(t)
	chmod(t, cfg.Base, 0o500)
	_, code, err := acquire(bounded(t), cfg, hello(1), func(string) {})
	if code != wire.CodeProtocol || !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("%d %v", code, err)
	}
}

func TestAcquireAdmissionLockError(t *testing.T) {
	cfg := fakeConfig(t)
	if err := os.MkdirAll(filepath.Join(cfg.Base, "locks", "admission.lock"), 0o700); err != nil {
		t.Fatal(err)
	}
	_, code, err := acquire(bounded(t), cfg, hello(1), func(string) {})
	if code != wire.CodeProtocol || !errors.Is(err, syscall.EISDIR) {
		t.Fatalf("%d %v", code, err)
	}
	l, c, why, err := attempt(cfg, hello(1), cfg.Topology, []int{0, 1, 2, 3}, filepath.Join(cfg.Base, "locks"))
	if l != nil || c != 0 || why != "" || !errors.Is(err, syscall.EISDIR) {
		t.Fatalf("%v %d %q %v", l, c, why, err)
	}
}

func TestAttemptCoreLockError(t *testing.T) {
	cfg := fakeConfig(t)
	locks := filepath.Join(cfg.Base, "locks")
	if err := os.MkdirAll(filepath.Join(locks, "core-2.lock"), 0o700); err != nil {
		t.Fatal(err)
	}
	l, c, why, err := attempt(cfg, hello(1), cfg.Topology, []int{0, 1, 2, 3}, locks)
	if l != nil || c != 0 || why != "" || !errors.Is(err, syscall.EISDIR) {
		t.Fatalf("%v %d %q %v", l, c, why, err)
	}
	for _, i := range []int{0, 1} { // the locks taken before the failure are released
		k, err := tryLock(filepath.Join(locks, "core-"+itoa(i)+".lock"))
		if err != nil || k == nil {
			t.Fatalf("core %d left held: %v", i, err)
		}
		k.release()
	}
}

func TestAttemptSampleError(t *testing.T) {
	cfg := fakeConfig(t)
	cfg.Stat = failStat(1)
	locks := filepath.Join(cfg.Base, "locks")
	if err := os.MkdirAll(locks, 0o700); err != nil {
		t.Fatal(err)
	}
	l, c, _, err := attempt(cfg, hello(1), cfg.Topology, []int{0, 1, 2, 3}, locks)
	if l != nil || c != 0 || !errors.Is(err, errBoom) || !strings.HasPrefix(err.Error(), "cpu usage: ") {
		t.Fatalf("%v %d %v", l, c, err)
	}
	allFree(t, cfg)
	cfg.Stat = failStat(1)
	if _, code, err := acquire(bounded(t), cfg, hello(1), func(string) {}); code != wire.CodeProtocol || !errors.Is(err, errBoom) {
		t.Fatalf("%d %v", code, err)
	}
}

func TestAcquireBusyAndOverloaded(t *testing.T) {
	cfg := fakeConfig(t)
	held, _, err := acquire(bounded(t), cfg, hello(3), func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	h := hello(1)
	_, code, err := acquire(bounded(t), cfg, h, func(string) {})
	if code != wire.CodeBusy || err == nil || err.Error() != "all offload slots are taken (3 of 4 cores in use, 1 reserved)" {
		t.Fatalf("%d %v", code, err)
	}
	held.release()
	allFree(t, cfg)

	cfg.Stat = busyStat(0, 4, 1, 5) // cores 0 and 1 are busy
	_, code, err = acquire(bounded(t), cfg, hello(3), func(string) {})
	if code != wire.CodeOverloaded || err == nil || err.Error() != "only 2 idle physical cores, 3 wanted" {
		t.Fatalf("%d %v", code, err)
	}
	allFree(t, cfg)
	l, _, err := acquire(bounded(t), cfg, hello(2), func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	defer l.release()
	if len(l.cores) != 2 || l.cores[0] != 2 || l.cores[1] != 3 {
		t.Fatalf("cores %v", l.cores)
	}
	if len(l.cpus) != 4 || l.cpus[0] != 2 || l.cpus[3] != 7 {
		t.Fatalf("cpus %v", l.cpus)
	}
}

func TestAcquireWaitsForItsWait(t *testing.T) {
	cfg := fakeConfig(t)
	held, _, err := acquire(bounded(t), cfg, hello(3), func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	defer held.release()
	var notes []string
	h := hello(1)
	h.WaitSec = 1
	start := time.Now()
	_, code, err := acquire(bounded(t), cfg, h, func(m string) { notes = append(notes, m) })
	el := time.Since(start)
	if code != wire.CodeBusy || err == nil {
		t.Fatalf("%d %v", code, err)
	}
	if el < time.Second || el > 2500*time.Millisecond {
		t.Errorf("waited %v for a 1 s wait", el)
	}
	if len(notes) != 1 || !strings.HasPrefix(notes[0], "waiting: all offload slots are taken") {
		t.Errorf("notes %q", notes)
	}
}

// holdAdmission takes the admission lock and shortens the wait of one attempt
// for it.
func holdAdmission(t *testing.T, cfg Config) *lock {
	t.Helper()
	locks := filepath.Join(cfg.Base, "locks")
	if err := os.MkdirAll(locks, 0o700); err != nil {
		t.Fatal(err)
	}
	adm, err := lockBlocking(filepath.Join(locks, "admission.lock"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	old := admissionLimit
	admissionLimit = 30 * time.Millisecond
	t.Cleanup(func() { admissionLimit = old })
	return adm
}

func TestAcquireOutlastsHeldAdmissionLock(t *testing.T) {
	cfg := fakeConfig(t)
	adm := holdAdmission(t, cfg)
	defer adm.release()
	var notes []string
	h := hello(1)
	h.WaitSec = 30
	l, code, err := acquire(bounded(t), cfg, h, func(m string) {
		// The first attempt has already given up on the lock.
		notes = append(notes, m)
		adm.release()
	})
	if err != nil {
		t.Fatalf("%d %v", code, err)
	}
	l.release()
	if len(notes) != 1 || notes[0] != "waiting: admission lock held for over 30ms by other admissions" {
		t.Errorf("notes %q", notes)
	}
}

func TestAcquireAdmissionLockHeldPastDeadline(t *testing.T) {
	cfg := fakeConfig(t)
	adm := holdAdmission(t, cfg)
	defer adm.release()
	l, code, err := acquire(bounded(t), cfg, hello(1), func(string) {})
	if l != nil || code != wire.CodeBusy || err == nil || err.Error() != "admission lock held for over 30ms by other admissions" {
		t.Fatalf("%v %d %v", l, code, err)
	}
}

func TestAcquireLoadBoundary(t *testing.T) {
	cfg := fakeConfig(t)
	cfg.LoadAvg = filepath.Join(t.TempDir(), "loadavg")
	write(t, cfg.LoadAvg, []byte("5.00 1 1 1/1 1\n"), time.Time{})
	h := hello(1)
	h.MaxLoad = 5
	l, _, err := acquire(bounded(t), cfg, h, func(string) {})
	if err != nil {
		t.Fatalf("a load equal to the threshold is admitted: %v", err)
	}
	l.release()
	h.MaxLoad = 4.9
	_, code, err := acquire(bounded(t), cfg, h, func(string) {})
	if code != wire.CodeOverloaded || err == nil || err.Error() != "load 5.0 is above the threshold 4.9" {
		t.Fatalf("%d %v", code, err)
	}
	h.MaxLoad = 0 // no threshold
	l, _, err = acquire(bounded(t), cfg, h, func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	l.release()
}

func TestLockBlocking(t *testing.T) {
	if k, err := lockBlocking(t.TempDir(), time.Second); !errors.Is(err, syscall.EISDIR) || k != nil {
		t.Fatalf("%v %v", k, err)
	}
	p := filepath.Join(t.TempDir(), "l")
	h, err := tryLock(p)
	if err != nil || h == nil {
		t.Fatal(err)
	}
	type res struct {
		k   *lock
		err error
	}
	c := make(chan res, 1)
	go func() {
		k, err := lockBlocking(p, 30*time.Millisecond)
		c <- res{k, err}
	}()
	select {
	case r := <-c:
		if r.k != nil || r.err == nil || !strings.Contains(r.err.Error(), "held for over 30ms") {
			t.Fatalf("%v %v", r.k, r.err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("lockBlocking did not give up")
	}
	h.release()
	k, err := lockBlocking(p, time.Second)
	if err != nil || k == nil {
		t.Fatal(err)
	}
	k.release()
}

func TestStatusTextGuards(t *testing.T) {
	cfg := fakeConfig(t)
	cfg.Topology = nil
	cfg.SysCPU = t.TempDir()
	if s := statusText(cfg); !strings.HasPrefix(s, "topology: ") {
		t.Fatalf("%q", s)
	}
	cfg = fakeConfig(t)
	l, _, err := acquire(bounded(t), cfg, hello(1), func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	defer l.release()
	s := statusText(cfg)
	if !strings.Contains(s, "4 physical cores, 1 reserved for others") || strings.Count(s, "OFFLOAD") != 1 || strings.Count(s, " free ") != 3 || !strings.Contains(s, "busy") {
		t.Fatalf("%q", s)
	}
	cfg.Stat = failStat(1)
	s = statusText(cfg)
	if strings.Contains(s, "busy") || strings.Count(s, "\ncore") != 4 {
		t.Fatalf("a failed sample shows no busy column: %q", s)
	}
}

// ---- agent units ----

func TestDefaults(t *testing.T) {
	c := Config{Home: t.TempDir()}
	c.defaults()
	if c.ProcStat != "/proc/stat" || c.LoadAvg != "/proc/loadavg" || c.SysCPU != "/sys/devices/system/cpu" ||
		c.Sample != 400*time.Millisecond || c.Poll != time.Second || c.IdleBelow != 0.25 {
		t.Fatalf("%+v", c)
	}
	if _, err := c.GoRoot("1.27.4"); err == nil || !strings.Contains(err.Error(), "toolchain go1.27.4 is not installed") {
		t.Fatalf("%v", err)
	}
	bin := filepath.Join(c.Home, "sdk", "go1.27.4", "bin")
	if err := os.MkdirAll(filepath.Join(bin, "go"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := c.GoRoot("1.27.4"); err == nil {
		t.Fatal("a directory is not a toolchain")
	}
	if err := os.Remove(filepath.Join(bin, "go")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(bin, "go"), nil, time.Time{})
	if d, err := c.GoRoot("1.27.4"); err != nil || d != filepath.Join(c.Home, "sdk", "go1.27.4") {
		t.Fatalf("%q %v", d, err)
	}
	kept := Config{ProcStat: "a", LoadAvg: "b", SysCPU: "c", Sample: 1, Poll: 2, IdleBelow: 0.5}
	kept.GoRoot = func(string) (string, error) { return "g", nil }
	kept.defaults()
	if kept.ProcStat != "a" || kept.LoadAvg != "b" || kept.SysCPU != "c" || kept.Sample != 1 || kept.Poll != 2 || kept.IdleBelow != 0.5 {
		t.Fatalf("defaults overwrote %+v", kept)
	}
	if d, _ := kept.GoRoot(""); d != "g" {
		t.Fatal("GoRoot overwritten")
	}
}

func TestTasksetPinGuards(t *testing.T) {
	got := TasksetPin([]int{3, 19})
	if strings.Join(got, " ") != "/usr/bin/taskset -c 3,19" {
		t.Fatalf("%v", got)
	}
}

func decodeFrames(t *testing.T, b []byte) (types []wire.Type, payloads [][]byte) {
	t.Helper()
	r := bytes.NewReader(b)
	for {
		ft, p, err := wire.ReadFrame(r, wire.MaxFrame)
		if err == io.EOF {
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		types = append(types, ft)
		payloads = append(payloads, p)
	}
}

func TestStreamWriter(t *testing.T) {
	var buf bytes.Buffer
	cancelled := 0
	l := &limiter{max: 100, cancel: func() { cancelled++ }}
	s := &streamWriter{&out{w: &buf}, wire.TStdout, l}
	if n, err := s.Write(make([]byte, 100)); n != 100 || err != nil || l.over.Load() || cancelled != 0 {
		t.Fatalf("at the limit: %d %v", n, err)
	}
	before := buf.Len()
	for i := 0; i < 2; i++ {
		if n, err := s.Write([]byte("x")); n != 1 || err != nil {
			t.Fatalf("over the limit: %d %v", n, err)
		}
	}
	if buf.Len() != before || !l.over.Load() || cancelled != 1 {
		t.Fatalf("over: %d frame bytes added, over=%v cancelled=%d", buf.Len()-before, l.over.Load(), cancelled)
	}

	buf.Reset()
	l = &limiter{max: 32<<10 + 10, cancel: func() {}}
	s = &streamWriter{&out{w: &buf}, wire.TStderr, l}
	if n, err := s.Write(make([]byte, 64<<10)); n != 64<<10 || err != nil {
		t.Fatalf("%d %v", n, err)
	}
	ts, ps := decodeFrames(t, buf.Bytes())
	if len(ts) != 1 || ts[0] != wire.TStderr || len(ps[0]) != 32<<10 || !l.over.Load() {
		t.Fatalf("a write is cut at the frame that crosses the limit: %v", ts)
	}

	buf.Reset()
	l = &limiter{max: 1 << 20, cancel: func() {}}
	s = &streamWriter{&out{w: &buf}, wire.TStdout, l}
	s.Write(make([]byte, 40<<10))
	ts, ps = decodeFrames(t, buf.Bytes())
	if len(ts) != 2 || len(ps[0]) != 32<<10 || len(ps[1]) != 8<<10 || l.used != 40<<10 {
		t.Fatalf("%d frames, used %d", len(ts), l.used)
	}

	s = &streamWriter{&out{w: &failWriter{}}, wire.TStdout, &limiter{max: 1 << 20, cancel: func() {}}}
	if n, err := s.Write([]byte("x")); n != 0 || !errors.Is(err, errBoom) {
		t.Fatalf("%d %v", n, err)
	}
}

func validHello() *wire.Hello {
	return &wire.Hello{Version: wire.Version, Op: "test", Go: "1.27.4", Cores: 1, MaxOutput: 1 << 20}
}

func TestValidateHelloBounds(t *testing.T) {
	arg := func(n int) []string { return []string{strings.Repeat("a", n)} }
	many := func(n int) []string { return make([]string, n) }
	for _, tc := range []struct {
		name string
		mod  func(h *wire.Hello)
		want string // "" = accepted
	}{
		{"valid", func(h *wire.Hello) {}, ""},
		{"version", func(h *wire.Hello) { h.Version = 99 }, "protocol version 99"},
		{"op", func(h *wire.Hello) { h.Op = "rm" }, `unknown operation "rm"`},
		{"args at the limit", func(h *wire.Hello) { h.Args = many(maxArgs) }, ""},
		{"args over the limit", func(h *wire.Hello) { h.Args = many(maxArgs + 1) }, "4097 arguments (limit 4096)"},
		{"nul", func(h *wire.Hello) { h.Args = []string{"a\x00b"} }, "NUL byte"},
		{"arg bytes at the limit", func(h *wire.Hello) { h.Args = arg(maxArgBytes) }, ""},
		{"arg bytes over the limit", func(h *wire.Hello) { h.Args = append(arg(maxArgBytes), "b") }, "arguments total 1048577 bytes"},
		{"env", func(h *wire.Hello) { h.Env = map[string]string{"A=B": "c"} }, "env"},
		{"cwd escapes", func(h *wire.Hello) { h.Cwd = "../x" }, `".."`},
		{"cwd dot", func(h *wire.Hello) { h.Cwd = "." }, ""},
		{"cwd sub", func(h *wire.Hello) { h.Cwd = "a/b" }, ""},
		{"go", func(h *wire.Hello) { h.Go = "1.27.4.5" }, `toolchain version "1.27.4.5"`},
		{"go short", func(h *wire.Hello) { h.Go = "1.27" }, ""},
		{"cores 0", func(h *wire.Hello) { h.Cores = 0 }, "cores 0 out of range"},
		{"cores 64", func(h *wire.Hello) { h.Cores = 64 }, ""},
		{"cores 65", func(h *wire.Hello) { h.Cores = 65 }, "cores 65 out of range"},
		{"wait -1", func(h *wire.Hello) { h.WaitSec = -1 }, "wait -1s out of range"},
		{"wait max", func(h *wire.Hello) { h.WaitSec = 24 * 3600 }, ""},
		{"wait over", func(h *wire.Hello) { h.WaitSec = 24*3600 + 1 }, "wait 86401s out of range"},
		{"output 1023", func(h *wire.Hello) { h.MaxOutput = 1<<10 - 1 }, "max output 1023 out of range"},
		{"output 1024", func(h *wire.Hello) { h.MaxOutput = 1 << 10 }, ""},
		{"output max", func(h *wire.Hello) { h.MaxOutput = 4 << 30 }, ""},
		{"output over", func(h *wire.Hello) { h.MaxOutput = 4<<30 + 1 }, "out of range"},
		{"exec no args", func(h *wire.Hello) { h.Op = "exec" }, `exec binary "" is not under .offload-bin/`},
		{"exec elsewhere", func(h *wire.Hello) { h.Op = "exec"; h.Args = []string{"bin/x"} }, `exec binary "bin/x" is not under`},
		{"exec ok", func(h *wire.Hello) { h.Op = "exec"; h.Args = []string{".offload-bin/x", "-v"} }, ""},
		{"exec escapes", func(h *wire.Hello) { h.Op = "exec"; h.Args = []string{".offload-bin/../../x"} }, "x"},
		{"test needs no binary", func(h *wire.Hello) { h.Op = "build" }, ""},
	} {
		h := validHello()
		tc.mod(h)
		err := validateHello(h)
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("%s: %v", tc.name, err)
		case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
			t.Errorf("%s: %v, want %q", tc.name, err, tc.want)
		}
	}
}

func TestReadLoad(t *testing.T) {
	cfg := Config{LoadAvg: filepath.Join(t.TempDir(), "missing")}
	if _, err := readLoad(cfg); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("%v", err)
	}
	write(t, cfg.LoadAvg, []byte("1.50 2 3 1/1 1\n"), time.Time{})
	if v, err := readLoad(cfg); err != nil || v != 1.5 {
		t.Fatalf("%v %v", v, err)
	}
}

func TestMaybeGC(t *testing.T) {
	old := time.Now().Add(-48 * time.Hour)
	setup := func(t *testing.T) (base, run string) {
		base = t.TempDir()
		run = filepath.Join(base, "runs", "crashed")
		write(t, filepath.Join(run, "f"), []byte("x"), old)
		if err := os.Chtimes(run, old, old); err != nil {
			t.Fatal(err)
		}
		return
	}
	t.Run("runs", func(t *testing.T) {
		base, run := setup(t)
		maybeGC(base, nil)
		if exists(run) || !exists(filepath.Join(base, "gc.stamp")) {
			t.Fatal("a stale run directory must go and the stamp be written")
		}
	})
	t.Run("fresh stamp", func(t *testing.T) {
		base, run := setup(t)
		write(t, filepath.Join(base, "gc.stamp"), nil, time.Now().Add(-59*time.Minute))
		maybeGC(base, nil)
		if !exists(run) {
			t.Fatal("GC ran within the hour")
		}
	})
	t.Run("old stamp", func(t *testing.T) {
		base, run := setup(t)
		write(t, filepath.Join(base, "gc.stamp"), nil, time.Now().Add(-61*time.Minute))
		maybeGC(base, nil)
		if exists(run) {
			t.Fatal("GC did not run after the hour")
		}
	})
	t.Run("lock held", func(t *testing.T) {
		base, run := setup(t)
		k, err := tryLock(filepath.Join(base, "gc.lock"))
		if err != nil || k == nil {
			t.Fatal(err)
		}
		defer k.release()
		maybeGC(base, nil)
		if !exists(run) || exists(filepath.Join(base, "gc.stamp")) {
			t.Fatal("another agent holds the GC lock")
		}
	})
	t.Run("lock unusable", func(t *testing.T) {
		base, run := setup(t)
		if err := os.Mkdir(filepath.Join(base, "gc.lock"), 0o700); err != nil {
			t.Fatal(err)
		}
		maybeGC(base, nil)
		if !exists(run) || exists(filepath.Join(base, "gc.stamp")) {
			t.Fatal("GC ran without its lock")
		}
	})
	t.Run("lock released", func(t *testing.T) {
		base, _ := setup(t)
		maybeGC(base, nil)
		k, err := tryLock(filepath.Join(base, "gc.lock"))
		if err != nil || k == nil {
			t.Fatalf("lock still held: %v", err)
		}
		k.release()
	})
}

func TestExitStatus(t *testing.T) {
	if c, s := exitStatus(nil, nil); c != 127 || s != "" {
		t.Fatalf("%d %q", c, s)
	}
	for _, tc := range []struct {
		script string
		code   int
		sig    string
	}{{"exit 0", 0, ""}, {"exit 3", 3, ""}, {"kill -9 $$", 137, "killed"}, {"kill -15 $$", 143, "terminated"}} {
		cmd := exec.Command("/bin/sh", "-c", tc.script)
		_ = cmd.Run()
		if c, s := exitStatus(cmd.ProcessState, nil); c != tc.code || s != tc.sig {
			t.Errorf("%s: %d %q", tc.script, c, s)
		}
	}
}

func TestBuildArgvAndEnv(t *testing.T) {
	h := &wire.Hello{Op: "test", Args: []string{"./..."}}
	join := func(h *wire.Hello) string { return strings.Join(buildArgv(h, "/g/go", "/tr", "/out"), " ") }
	if got := join(h); got != "/g/go test ./..." {
		t.Fatal(got)
	}
	h.Op = "fuzz"
	if got := join(h); got != "/g/go test ./..." {
		t.Fatal(got)
	}
	h.Op = "bench"
	if got := join(h); got != "/g/go test -run=^$ -bench=. -benchmem ./..." {
		t.Fatal(got)
	}
	h.Op = "build"
	if got := join(h); got != "/g/go build ./..." {
		t.Fatal(got)
	}
	h.BuildOut = true
	if got := join(h); got != "/g/go build -o /out/ ./..." {
		t.Fatal(got)
	}
	h = &wire.Hello{Op: "exec", Args: []string{".offload-bin/t", "-v", "x"}}
	if got := join(h); got != "/tr/.offload-bin/t -v x" {
		t.Fatal(got)
	}

	cfg := Config{Base: "/b", Home: "/h"}
	env := runEnv(cfg, &wire.Hello{Env: map[string]string{"Z": "1", "A": "2"}}, "/g", "/run", 3)
	want := []string{"HOME=/h", "PATH=/g/bin:/usr/local/bin:/usr/bin:/bin", "LANG=C.UTF-8", "GOROOT=/g", "GOENV=off",
		"GOTOOLCHAIN=local", "GOFLAGS=", "GOCACHE=/b/gocache", "GOMODCACHE=/b/gomod", "GOPATH=/b/gopath",
		"TMPDIR=/run/tmp", "GOMAXPROCS=3", "A=2", "Z=1"}
	if strings.Join(env, "\n") != strings.Join(want, "\n") {
		t.Fatalf("%q", env)
	}
}

// frames builds an input stream.
type frameSpec struct {
	t wire.Type
	p []byte
}

func stream(t *testing.T, specs ...frameSpec) *bytes.Buffer {
	t.Helper()
	var b bytes.Buffer
	for _, s := range specs {
		if err := wire.WriteFrame(&b, s.t, s.p); err != nil {
			t.Fatal(err)
		}
	}
	return &b
}

func blobOf(data []byte) []byte {
	s := sha256.Sum256(data)
	return append(append([]byte{}, s[:]...), data...)
}

func TestReceive(t *testing.T) {
	data := []byte("abc")
	h := hashOf(data)
	entry := wire.Entry{Path: "a", Mode: 0o644, Size: 3, Hash: h}
	refused := func(t *testing.T, err error, code int, sub string) {
		t.Helper()
		var re *refusal
		if !errors.As(err, &re) || re.code != code || !strings.Contains(re.msg, sub) {
			t.Fatalf("%v, want code %d %q", err, code, sub)
		}
	}
	run := func(t *testing.T, st store, m []wire.Entry, specs ...frameSpec) (*bytes.Buffer, error) {
		var o bytes.Buffer
		err := receive(stream(t, specs...), &out{w: &o}, st, m)
		return &o, err
	}

	t.Run("upload", func(t *testing.T) {
		st := store{t.TempDir()}
		o, err := run(t, st, []wire.Entry{entry, entry}, frameSpec{wire.TBlob, blobOf(data)}, frameSpec{wire.TEnd, nil})
		if err != nil || !st.has(h) {
			t.Fatalf("%v", err)
		}
		_, ps := decodeFrames(t, o.Bytes())
		var need wire.Need
		if err := wire.DecodeJSON(ps[0], &need); err != nil || len(need.Hashes) != 1 || need.Hashes[0] != h {
			t.Fatalf("a duplicated hash is asked for once: %+v %v", need, err)
		}
	})
	t.Run("cached", func(t *testing.T) {
		st := store{t.TempDir()}
		if err := st.put(h, data); err != nil {
			t.Fatal(err)
		}
		o, err := run(t, st, []wire.Entry{entry}, frameSpec{wire.TEnd, nil})
		if err != nil {
			t.Fatal(err)
		}
		_, ps := decodeFrames(t, o.Bytes())
		var need wire.Need
		if err := wire.DecodeJSON(ps[0], &need); err != nil || len(need.Hashes) != 0 {
			t.Fatalf("%+v %v", need, err)
		}
	})
	t.Run("need write fails", func(t *testing.T) {
		err := receive(stream(t), &out{w: &failWriter{}}, store{t.TempDir()}, nil)
		if !errors.Is(err, errBoom) {
			t.Fatalf("%v", err)
		}
	})
	t.Run("eof", func(t *testing.T) {
		if _, err := run(t, store{t.TempDir()}, nil); !errors.Is(err, io.EOF) {
			t.Fatalf("%v", err)
		}
	})
	t.Run("missing", func(t *testing.T) {
		_, err := run(t, store{t.TempDir()}, []wire.Entry{entry}, frameSpec{wire.TEnd, nil})
		refused(t, err, wire.CodeProtocol, "upload ended with 1 blobs missing")
	})
	t.Run("short blob", func(t *testing.T) {
		_, err := run(t, store{t.TempDir()}, []wire.Entry{entry}, frameSpec{wire.TBlob, make([]byte, 31)})
		refused(t, err, wire.CodeProtocol, "short blob frame")
		st := store{t.TempDir()}
		_, err = run(t, st, nil, frameSpec{wire.TBlob, make([]byte, 32)}, frameSpec{wire.TEnd, nil})
		refused(t, err, wire.CodeProtocol, "was not requested")
	})
	t.Run("unrequested", func(t *testing.T) {
		_, err := run(t, store{t.TempDir()}, []wire.Entry{entry}, frameSpec{wire.TBlob, blobOf([]byte("other"))})
		refused(t, err, wire.CodeProtocol, "was not requested")
	})
	t.Run("wrong size", func(t *testing.T) {
		for _, p := range [][]byte{blobOf([]byte("ab")), blobOf([]byte("abcd"))} {
			b := append(append([]byte{}, mustHex(t, h)...), p[32:]...)
			_, err := run(t, store{t.TempDir()}, []wire.Entry{entry}, frameSpec{wire.TBlob, b})
			refused(t, err, wire.CodeRefused, "has the wrong size")
		}
	})
	t.Run("wrong content", func(t *testing.T) {
		b := append(append([]byte{}, mustHex(t, h)...), "xyz"...)
		_, err := run(t, store{t.TempDir()}, []wire.Entry{entry}, frameSpec{wire.TBlob, b})
		refused(t, err, wire.CodeRefused, "does not match its hash")
	})
	t.Run("cancel", func(t *testing.T) {
		_, err := run(t, store{t.TempDir()}, nil, frameSpec{wire.TCancel, nil})
		var re *refusal
		if err == nil || errors.As(err, &re) || err.Error() != "cancelled during upload" {
			t.Fatalf("%v", err)
		}
	})
	t.Run("unexpected", func(t *testing.T) {
		_, err := run(t, store{t.TempDir()}, nil, frameSpec{wire.TStdout, nil})
		refused(t, err, wire.CodeProtocol, "unexpected frame 'S' during upload")
	})
}

func mustHex(t *testing.T, h string) []byte {
	t.Helper()
	b, err := hex.DecodeString(h)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func untar(t *testing.T, o []byte) (names []string, content map[string]string, modes map[string]int64, types []wire.Type) {
	t.Helper()
	ts, ps := decodeFrames(t, o)
	var tarball []byte
	for i, ft := range ts {
		if ft == wire.TArtifact {
			tarball = append(tarball, ps[i]...)
		}
	}
	types = ts
	content, modes = map[string]string{}, map[string]int64{}
	tr := tar.NewReader(bytes.NewReader(tarball))
	for {
		hd, err := tr.Next()
		if err == io.EOF {
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(tr)
		names = append(names, hd.Name)
		content[hd.Name] = string(b)
		modes[hd.Name] = hd.Mode
	}
}

func fuzzHello(m ...wire.Entry) *wire.Hello { return &wire.Hello{Op: "fuzz", Manifest: m} }

func TestSendArtifactsFuzz(t *testing.T) {
	tr := t.TempDir()
	write(t, filepath.Join(tr, "testdata", "fuzz", "FuzzA", "new"), []byte("crash"), time.Time{})
	write(t, filepath.Join(tr, "testdata", "fuzz", "FuzzA", "known"), []byte("old"), time.Time{})
	write(t, filepath.Join(tr, "pkg", "testdata", "fuzz", "FuzzB", "deep"), []byte("deep"), time.Time{})
	write(t, filepath.Join(tr, "xtestdata", "fuzz", "FuzzC", "no"), []byte("no"), time.Time{})
	write(t, filepath.Join(tr, "other", "file"), []byte("no"), time.Time{})
	if err := os.Chmod(filepath.Join(tr, "pkg", "testdata", "fuzz", "FuzzB", "deep"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("new", filepath.Join(tr, "testdata", "fuzz", "FuzzA", "link")); err != nil {
		t.Fatal(err)
	}
	var o bytes.Buffer
	h := fuzzHello(wire.Entry{Path: "testdata/fuzz/FuzzA/known"})
	if err := sendArtifacts(&out{w: &o}, h, tr, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	got, content, modes, types := untar(t, o.Bytes())
	if strings.Join(got, ",") != "pkg/testdata/fuzz/FuzzB/deep,testdata/fuzz/FuzzA/new" {
		t.Fatalf("%v", got)
	}
	if content["testdata/fuzz/FuzzA/new"] != "crash" || modes["testdata/fuzz/FuzzA/new"] != 0o644 || modes["pkg/testdata/fuzz/FuzzB/deep"] != 0o755 {
		t.Fatalf("%v %v", content, modes)
	}
	if types[len(types)-1] != wire.TArtifactEnd {
		t.Fatalf("%v", types)
	}
}

func TestSendArtifactsNothingToSend(t *testing.T) {
	tr := t.TempDir()
	if err := os.MkdirAll(filepath.Join(tr, "testdata", "fuzz", "FuzzA", "dir"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, h := range []*wire.Hello{fuzzHello(), {Op: "test"}, {Op: "build"}} {
		var o bytes.Buffer
		if err := sendArtifacts(&out{w: &o}, h, tr, t.TempDir()); err != nil || o.Len() != 0 {
			t.Errorf("%s: %v, %d bytes", h.Op, err, o.Len())
		}
	}
	empty := t.TempDir()
	if err := os.Mkdir(filepath.Join(empty, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	var o bytes.Buffer
	if err := sendArtifacts(&out{w: &o}, &wire.Hello{Op: "build", BuildOut: true}, tr, empty); err != nil || o.Len() != 0 {
		t.Fatalf("%v %d", err, o.Len())
	}
}

func TestSendArtifactsBuild(t *testing.T) {
	outDir := t.TempDir()
	write(t, filepath.Join(outDir, "b.bin"), []byte("B"), time.Time{})
	write(t, filepath.Join(outDir, "a.bin"), []byte("A"), time.Time{})
	var o bytes.Buffer
	if err := sendArtifacts(&out{w: &o}, &wire.Hello{Op: "build", BuildOut: true}, t.TempDir(), outDir); err != nil {
		t.Fatal(err)
	}
	got, content, _, _ := untar(t, o.Bytes())
	if strings.Join(got, ",") != "a.bin,b.bin" || content["b.bin"] != "B" {
		t.Fatalf("%v %v", got, content)
	}
	err := sendArtifacts(&out{w: io.Discard}, &wire.Hello{Op: "build", BuildOut: true}, t.TempDir(), filepath.Join(outDir, "missing"))
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("%v", err)
	}
}

func TestSendArtifactsLimits(t *testing.T) {
	outDir := t.TempDir()
	for i := 0; i < maxArtifactCnt; i++ {
		write(t, filepath.Join(outDir, "f"+itoa(i)), nil, time.Time{})
	}
	h := &wire.Hello{Op: "build", BuildOut: true}
	if err := sendArtifacts(&out{w: io.Discard}, h, t.TempDir(), outDir); err != nil {
		t.Fatalf("%d files are allowed: %v", maxArtifactCnt, err)
	}
	write(t, filepath.Join(outDir, "extra"), nil, time.Time{})
	if err := sendArtifacts(&out{w: io.Discard}, h, t.TempDir(), outDir); err == nil || !strings.Contains(err.Error(), "5001 result files (limit 5000)") {
		t.Fatalf("%v", err)
	}

	sparse := func(size int64) string {
		d := t.TempDir()
		f, err := os.Create(filepath.Join(d, "big"))
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if err := f.Truncate(size); err != nil {
			t.Skipf("no sparse files: %v", err)
		}
		return d
	}
	if err := sendArtifacts(&out{w: io.Discard}, h, t.TempDir(), sparse(maxArtifact+1)); err == nil || !strings.Contains(err.Error(), "results exceed 1073741824 bytes") {
		t.Fatalf("%v", err)
	}
	if testing.Short() {
		t.Skip("streams 1 GiB")
	}
	if err := sendArtifacts(&out{w: io.Discard}, h, t.TempDir(), sparse(maxArtifact)); err != nil {
		t.Fatalf("exactly the limit is allowed: %v", err)
	}
}

func TestSendArtifactsErrors(t *testing.T) {
	h := &wire.Hello{Op: "build", BuildOut: true}
	one := func(size int, more ...int) string {
		d := t.TempDir()
		write(t, filepath.Join(d, "a"), make([]byte, size), time.Time{})
		for i, m := range more {
			write(t, filepath.Join(d, "b"+itoa(i)), make([]byte, m), time.Time{})
		}
		return d
	}
	t.Run("unreadable", func(t *testing.T) {
		notRoot(t)
		d := one(3)
		chmod(t, filepath.Join(d, "a"), 0)
		if err := sendArtifacts(&out{w: io.Discard}, h, t.TempDir(), d); !errors.Is(err, fs.ErrPermission) {
			t.Fatalf("%v", err)
		}
	})
	for _, tc := range []struct {
		name  string
		dir   string
		okays int
	}{
		{"header", one(chunk-1024, 1), 0},
		{"close", one(chunk - 1024), 0},
		{"copy", one(chunk + 10), 0},
		{"flush", one(3), 0},
		{"end", one(3), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := sendArtifacts(&out{w: &failWriter{n: tc.okays}}, h, t.TempDir(), tc.dir)
			if !errors.Is(err, errBoom) {
				t.Fatalf("%v", err)
			}
		})
	}
}

// onceWriter fails exactly one write, the (n+1)th, then recovers: a guard
// that swallows the error cannot be rescued by a writer that keeps failing.
type onceWriter struct{ n, calls int }

func (w *onceWriter) Write(p []byte) (int, error) {
	w.calls++
	if w.calls == w.n+1 {
		return 0, errBoom
	}
	return len(p), nil
}

func TestSendArtifactsTransientFailure(t *testing.T) {
	h := &wire.Hello{Op: "build", BuildOut: true}
	dirWith := func(size int, lock bool) string {
		d := t.TempDir()
		write(t, filepath.Join(d, "a"), make([]byte, size), time.Time{})
		if lock {
			write(t, filepath.Join(d, "b"), make([]byte, 1), time.Time{})
			chmod(t, filepath.Join(d, "b"), 0)
		}
		return d
	}
	// The failing frame is the first, flushed by the header of the second file
	// (a file is opened before its header is written, so the second one must be
	// readable here); the error must be the writer's.
	t.Run("header", func(t *testing.T) {
		d := dirWith(chunk-1024, false)
		write(t, filepath.Join(d, "b"), make([]byte, 1), time.Time{})
		err := sendArtifacts(&out{w: &onceWriter{}}, h, t.TempDir(), d)
		if !errors.Is(err, errBoom) {
			t.Fatalf("%v", err)
		}
	})
	t.Run("copy", func(t *testing.T) {
		notRoot(t)
		err := sendArtifacts(&out{w: &onceWriter{}}, h, t.TempDir(), dirWith(chunk+10, true))
		if !errors.Is(err, errBoom) {
			t.Fatalf("%v", err)
		}
	})
	t.Run("close", func(t *testing.T) {
		err := sendArtifacts(&out{w: &onceWriter{}}, h, t.TempDir(), dirWith(chunk-1024, false))
		if !errors.Is(err, errBoom) {
			t.Fatalf("%v", err)
		}
	})
	t.Run("flush", func(t *testing.T) {
		err := sendArtifacts(&out{w: &onceWriter{}}, h, t.TempDir(), dirWith(3, false))
		if !errors.Is(err, errBoom) {
			t.Fatalf("%v", err)
		}
	})
}

func TestSendArtifactsReadFailure(t *testing.T) {
	d := t.TempDir()
	write(t, filepath.Join(d, "a"), make([]byte, 100), time.Time{})
	orig := artifactReader
	t.Cleanup(func() { artifactReader = orig })
	artifactReader = func(*os.File) io.Reader {
		return io.MultiReader(bytes.NewReader(make([]byte, 10)), iotest.ErrReader(errBoom))
	}
	err := sendArtifacts(&out{w: io.Discard}, &wire.Hello{Op: "build", BuildOut: true}, t.TempDir(), d)
	if !errors.Is(err, errBoom) {
		t.Fatalf("a read error must surface as itself: %v", err)
	}
}

// An open that fails for a reason other than "no longer there" is an error of
// the run, not a skipped file (the stand-in returns a usable file with its
// error, so ignoring the error would not crash but send the file).
func TestSendArtifactsOpenFailure(t *testing.T) {
	d := t.TempDir()
	write(t, filepath.Join(d, "a"), make([]byte, 100), time.Time{})
	orig := openArtifact
	t.Cleanup(func() { openArtifact = orig })
	openArtifact = func(p string) (*os.File, os.FileInfo, error) {
		f, fi, _ := orig(p)
		return f, fi, errBoom
	}
	err := sendArtifacts(&out{w: io.Discard}, &wire.Hello{Op: "build", BuildOut: true}, t.TempDir(), d)
	if !errors.Is(err, errBoom) {
		t.Fatalf("an open failure must surface as itself: %v", err)
	}
}

func TestChunker(t *testing.T) {
	var buf bytes.Buffer
	c := &chunker{o: &out{w: &buf}}
	if err := c.flush(); err != nil || buf.Len() != 0 {
		t.Fatalf("an empty buffer writes no frame: %v %d", err, buf.Len())
	}
	if n, err := c.Write(make([]byte, chunk-1)); n != chunk-1 || err != nil || buf.Len() != 0 {
		t.Fatalf("%d %v %d", n, err, buf.Len())
	}
	if n, err := c.Write(make([]byte, 2)); n != 2 || err != nil {
		t.Fatalf("%d %v", n, err)
	}
	ts, ps := decodeFrames(t, buf.Bytes())
	if len(ts) != 1 || ts[0] != wire.TArtifact || len(ps[0]) != chunk || len(c.buf) != 1 {
		t.Fatalf("%v buffered %d", ts, len(c.buf))
	}
	if err := c.flush(); err != nil || len(c.buf) != 0 {
		t.Fatalf("%v %d", err, len(c.buf))
	}
	c = &chunker{o: &out{w: &failWriter{}}}
	if n, err := c.Write(make([]byte, chunk)); n != 0 || !errors.Is(err, errBoom) {
		t.Fatalf("%d %v", n, err)
	}
}

// ---- Serve ----

type gotFrame struct {
	t wire.Type
	p []byte
}

type served struct {
	frames []gotFrame
	err    error
}

func (s served) of(ft wire.Type) []gotFrame {
	var out []gotFrame
	for _, f := range s.frames {
		if f.t == ft {
			out = append(out, f)
		}
	}
	return out
}

func (s served) refusal(t *testing.T, code int, sub string) {
	t.Helper()
	rs := s.of(wire.TRefuse)
	if len(rs) != 1 {
		t.Fatalf("%d refusals in %v (err %v)", len(rs), s.types(), s.err)
	}
	var r wire.Refuse
	if err := wire.DecodeJSON(rs[0].p, &r); err != nil {
		t.Fatal(err)
	}
	if r.Code != code || !strings.Contains(r.Msg, sub) {
		t.Fatalf("refusal %d %q, want %d %q", r.Code, r.Msg, code, sub)
	}
	if s.err != nil {
		t.Fatalf("a refusal returns nil, got %v", s.err)
	}
	if len(s.of(wire.TExit)) != 0 {
		t.Fatal("a refused run has an exit frame")
	}
}

func (s served) types() string {
	var b strings.Builder
	for _, f := range s.frames {
		b.WriteByte(byte(f.t))
	}
	return b.String()
}

func (s served) exit(t *testing.T) wire.Exit {
	t.Helper()
	es := s.of(wire.TExit)
	if len(es) != 1 {
		t.Fatalf("%d exit frames in %q (err %v)", len(es), s.types(), s.err)
	}
	var e wire.Exit
	if err := wire.DecodeJSON(es[0].p, &e); err != nil {
		t.Fatal(err)
	}
	return e
}

func (s served) text(ft wire.Type) string {
	var b strings.Builder
	for _, f := range s.of(ft) {
		b.Write(f.p)
	}
	return b.String()
}

func collect(t *testing.T, b []byte, err error) served {
	t.Helper()
	ts, ps := decodeFrames(t, b)
	s := served{err: err}
	for i := range ts {
		s.frames = append(s.frames, gotFrame{ts[i], ps[i]})
	}
	return s
}

// serveBytes runs Serve over a fixed input.
func serveBytes(t *testing.T, cfg Config, in io.Reader) served {
	t.Helper()
	var o bytes.Buffer
	done := make(chan error, 1)
	go func() { done <- Serve(context.Background(), in, &o, cfg) }()
	select {
	case err := <-done:
		return collect(t, o.Bytes(), err)
	case <-time.After(20 * time.Second):
		t.Fatal("Serve did not return")
		return served{}
	}
}

// serveLive runs Serve over a pipe that stays open until Serve returns, with
// client driving the other end.
func serveLive(t *testing.T, cfg Config, client func(pw *io.PipeWriter)) served {
	t.Helper()
	pr, pw := io.Pipe()
	var o bytes.Buffer
	done := make(chan error, 1)
	go func() { done <- Serve(context.Background(), pr, &o, cfg) }()
	cdone := make(chan struct{})
	go func() { defer close(cdone); client(pw) }()
	var err error
	select {
	case err = <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("Serve did not return")
	}
	pw.Close()
	<-cdone
	return collect(t, o.Bytes(), err)
}

type testFile struct {
	path string
	mode uint32
	data []byte
}

func (f testFile) entry() wire.Entry {
	return wire.Entry{Path: f.path, Mode: f.mode, Size: int64(len(f.data)), Hash: hashOf(f.data)}
}

func script(body string) testFile {
	return testFile{".offload-bin/run.sh", 0o755, []byte("#!/bin/sh\n" + body + "\n")}
}

func execHello(files ...testFile) *wire.Hello {
	h := &wire.Hello{Version: wire.Version, Op: "exec", Args: []string{".offload-bin/run.sh"}, Go: "1.27.4", Cores: 1, MaxOutput: 1 << 20}
	for _, f := range files {
		h.Manifest = append(h.Manifest, f.entry())
	}
	return h
}

// upload sends the request, the blobs and the end of the upload.
func upload(pw *io.PipeWriter, h *wire.Hello, files ...testFile) {
	_ = wire.WriteJSON(pw, wire.THello, h)
	for _, f := range files {
		_ = wire.WriteFrame(pw, wire.TBlob, blobOf(f.data))
	}
	_ = wire.WriteFrame(pw, wire.TEnd, nil)
}

// serveCfg is fakeConfig with a fake toolchain whose go prints body.
func serveCfg(t *testing.T, gobody string) Config {
	t.Helper()
	cfg := fakeConfig(t)
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "bin", "go"), []byte("#!/bin/sh\n"+gobody+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg.GoRoot = func(string) (string, error) { return root, nil }
	cfg.Build = "test-build"
	return cfg
}

func hellos(t *testing.T, h *wire.Hello) *bytes.Buffer {
	return stream(t, frameSpec{wire.THello, mustJSON(t, h)})
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := wire.WriteJSON(&b, wire.THello, v); err != nil {
		t.Fatal(err)
	}
	_, p, err := wire.ReadFrame(&b, wire.MaxFrame)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestServeWriteAndReadErrors(t *testing.T) {
	cfg := serveCfg(t, "")
	if err := Serve(context.Background(), strings.NewReader(""), &failWriter{}, cfg); !errors.Is(err, errBoom) {
		t.Fatalf("ready: %v", err)
	}
	r := serveBytes(t, cfg, strings.NewReader(""))
	if !errors.Is(r.err, io.EOF) || len(r.frames) != 1 || r.frames[0].t != wire.TReady {
		t.Fatalf("%v %q", r.err, r.types())
	}
	var ready wire.Ready
	if err := wire.DecodeJSON(r.frames[0].p, &ready); err != nil || ready.Version != wire.Version || ready.Build != "test-build" {
		t.Fatalf("%+v %v", ready, err)
	}
	err := Serve(context.Background(), hellos(t, execHello()), &failWriter{n: 1}, cfg)
	if !errors.Is(err, errBoom) {
		t.Fatalf("need: %v", err)
	}
}

func TestServeRefusals(t *testing.T) {
	cfg := serveCfg(t, "")
	t.Run("not a request", func(t *testing.T) {
		serveBytes(t, cfg, stream(t, frameSpec{wire.TEnd, nil})).refusal(t, wire.CodeProtocol, `expected a request, got frame 'E'`)
	})
	t.Run("bad json", func(t *testing.T) {
		serveBytes(t, cfg, stream(t, frameSpec{wire.THello, []byte("{")})).refusal(t, wire.CodeProtocol, "bad request")
	})
	t.Run("invalid", func(t *testing.T) {
		h := execHello()
		h.Version = 99
		serveBytes(t, cfg, hellos(t, h)).refusal(t, wire.CodeRefused, "protocol version 99")
	})
	t.Run("bad manifest", func(t *testing.T) {
		h := execHello(testFile{"../x", 0o644, []byte("x")})
		serveBytes(t, cfg, hellos(t, h)).refusal(t, wire.CodeRefused, "")
	})
	t.Run("no toolchain", func(t *testing.T) {
		c := cfg
		c.GoRoot = func(string) (string, error) { return "", errors.New("no such toolchain") }
		serveBytes(t, c, hellos(t, execHello())).refusal(t, wire.CodeRefused, "no such toolchain")
	})
	t.Run("state directory", func(t *testing.T) {
		c := cfg
		blocker := filepath.Join(t.TempDir(), "file")
		write(t, blocker, nil, time.Time{})
		c.Base = filepath.Join(blocker, "state")
		serveBytes(t, c, hellos(t, execHello())).refusal(t, wire.CodeProtocol, "state directory: ")
	})
	t.Run("too many cores", func(t *testing.T) {
		h := execHello()
		h.Cores = 4
		serveLiveUpload(t, cfg, h).refusal(t, wire.CodeRefused, "4 cores requested")
	})
	t.Run("missing blob", func(t *testing.T) {
		f := script("true")
		serveLive(t, cfg, func(pw *io.PipeWriter) { upload(pw, execHello(f)) }).refusal(t, wire.CodeProtocol, "upload ended with 1 blobs missing")
	})
}

func serveLiveUpload(t *testing.T, cfg Config, h *wire.Hello, files ...testFile) served {
	return serveLive(t, cfg, func(pw *io.PipeWriter) { upload(pw, h, files...) })
}

func TestServeStatus(t *testing.T) {
	cfg := serveCfg(t, "")
	h := execHello()
	h.Op = "status"
	r := serveBytes(t, cfg, hellos(t, h))
	if e := r.exit(t); !strings.Contains(e.Status, "4 physical cores") || r.err != nil {
		t.Fatalf("%+v %v", e, r.err)
	}
}

func TestServeRuns(t *testing.T) {
	cfg := serveCfg(t, "echo go \"$@\"")
	f := script("echo out; echo err >&2; pwd; exit 3")
	h := execHello(f)
	r := serveLiveUpload(t, cfg, h, f)
	if r.err != nil {
		t.Fatal(r.err)
	}
	e := r.exit(t)
	if e.Code != 3 || e.Signal != "" || len(e.Cores) != 2 || e.Msg != "" {
		t.Fatalf("%+v", e)
	}
	if !strings.HasPrefix(r.text(wire.TStdout), "out\n") || !strings.HasSuffix(strings.TrimSpace(r.text(wire.TStdout)), "/tree") || r.text(wire.TStderr) != "err\n" {
		t.Fatalf("%q %q", r.text(wire.TStdout), r.text(wire.TStderr))
	}
	if r.types()[0] != byte(wire.TReady) || r.types()[1] != byte(wire.TNeed) || r.types()[len(r.types())-1] != byte(wire.TExit) {
		t.Fatalf("%q", r.types())
	}
	if got := names(t, filepath.Join(cfg.Base, "runs")); len(got) != 0 {
		t.Fatalf("run directory left: %v", got)
	}
	allFree(t, cfg)

	// the second run finds the object in the store: nothing is asked for
	r = serveLive(t, cfg, func(pw *io.PipeWriter) { upload(pw, h) })
	var need wire.Need
	if err := wire.DecodeJSON(r.of(wire.TNeed)[0].p, &need); err != nil || len(need.Hashes) != 0 || r.exit(t).Code != 3 {
		t.Fatalf("%+v %v", need, err)
	}

	// a working directory under the tree
	h.Cwd = "sub/dir"
	r = serveLive(t, cfg, func(pw *io.PipeWriter) { upload(pw, h) })
	if !strings.HasSuffix(strings.TrimSpace(r.text(wire.TStdout)), "/tree/sub/dir") {
		t.Fatalf("%q", r.text(wire.TStdout))
	}
}

func TestServeToolchainOps(t *testing.T) {
	cfg := serveCfg(t, `echo "$@"`)
	var pinned []int
	cfg.Pin = func(cpus []int) []string { pinned = append([]int(nil), cpus...); return []string{"/usr/bin/env"} }
	for _, tc := range []struct {
		op    string
		args  []string
		want  string
		cores int
	}{
		{"test", []string{"./..."}, "test ./...\n", 2},
		{"bench", []string{"./x"}, "test -run=^$ -bench=. -benchmem ./x\n", 1},
	} {
		h := execHello()
		h.Op, h.Args = tc.op, tc.args
		r := serveLiveUpload(t, cfg, h)
		if e := r.exit(t); e.Code != 0 || len(e.Cores) != tc.cores || len(pinned) != tc.cores {
			t.Fatalf("%s: %+v pinned %v", tc.op, e, pinned)
		}
		if r.text(wire.TStdout) != tc.want {
			t.Fatalf("%s: %q", tc.op, r.text(wire.TStdout))
		}
	}
}

func TestServeArtifacts(t *testing.T) {
	t.Run("fuzz", func(t *testing.T) {
		cfg := serveCfg(t, "mkdir -p testdata/fuzz/FuzzX && echo crash > testdata/fuzz/FuzzX/c1")
		h := execHello()
		h.Op, h.Args = "fuzz", []string{"./..."}
		r := serveLiveUpload(t, cfg, h)
		var o bytes.Buffer
		for _, f := range r.frames {
			_ = wire.WriteFrame(&o, f.t, f.p)
		}
		got, content, _, types := untar(t, o.Bytes())
		if len(got) != 1 || content["testdata/fuzz/FuzzX/c1"] != "crash\n" || r.exit(t).Code != 0 {
			t.Fatalf("%v %v", got, content)
		}
		if types[len(types)-2] != wire.TArtifactEnd {
			t.Fatalf("%q", r.types())
		}
	})
	t.Run("build", func(t *testing.T) {
		cfg := serveCfg(t, `echo bin > "$3out.bin"`)
		h := execHello()
		h.Op, h.Args, h.BuildOut = "build", []string{"./..."}, true
		r := serveLiveUpload(t, cfg, h)
		var o bytes.Buffer
		for _, f := range r.frames {
			_ = wire.WriteFrame(&o, f.t, f.p)
		}
		got, content, _, _ := untar(t, o.Bytes())
		if len(got) != 1 || content["out.bin"] != "bin\n" {
			t.Fatalf("%v %v", got, content)
		}
	})
	t.Run("artifact error", func(t *testing.T) {
		cfg := serveCfg(t, `rm -rf "$3"`)
		h := execHello()
		h.Op, h.Args, h.BuildOut = "build", []string{"./..."}, true
		e := serveLiveUpload(t, cfg, h).exit(t)
		if e.Code != 0 || !strings.HasPrefix(e.Msg, "artifacts: ") {
			t.Fatalf("%+v", e)
		}
	})
}

func TestServeStartFailure(t *testing.T) {
	cfg := serveCfg(t, "")
	f := script("true")
	f.mode = 0o644
	e := serveLiveUpload(t, cfg, execHello(f), f).exit(t)
	if e.Code != 127 || e.Msg == "" {
		t.Fatalf("%+v", e)
	}
}

func TestServeOutputLimit(t *testing.T) {
	cfg := serveCfg(t, "")
	f := script("i=0; while [ $i -lt 3000 ]; do echo aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa; i=$((i+1)); done")
	h := execHello(f)
	h.MaxOutput = 1 << 10
	r := serveLiveUpload(t, cfg, h, f)
	e := r.exit(t)
	if e.Code != wire.CodeOutput || e.Msg != "output exceeded 1024 bytes; the run was stopped" {
		t.Fatalf("%+v", e)
	}
	if len(r.text(wire.TStdout)) > 2<<10 {
		t.Fatalf("%d bytes streamed", len(r.text(wire.TStdout)))
	}
	f2 := script("echo fine")
	h = execHello(f2)
	h.MaxOutput = 1 << 10
	if e := serveLiveUpload(t, cfg, h, f2).exit(t); e.Code != 0 || e.Msg != "" {
		t.Fatalf("%+v", e)
	}
}

func TestServeCancel(t *testing.T) {
	for _, how := range []string{"frame", "close"} {
		t.Run(how, func(t *testing.T) {
			cfg := serveCfg(t, "")
			f := script("sleep 5")
			start := time.Now()
			r := serveLive(t, cfg, func(pw *io.PipeWriter) {
				upload(pw, execHello(f), f)
				time.Sleep(300 * time.Millisecond)
				if how == "frame" {
					_ = wire.WriteFrame(pw, wire.TCancel, nil)
				} else {
					pw.Close()
				}
			})
			e := r.exit(t)
			if e.Code != 128+int(syscall.SIGTERM) || e.Signal != "terminated" || time.Since(start) > 4*time.Second {
				t.Fatalf("%+v after %v", e, time.Since(start))
			}
			allFree(t, cfg)
		})
	}
}

func TestServeCancelDuringUpload(t *testing.T) {
	cfg := serveCfg(t, "")
	f := script("true")
	r := serveLive(t, cfg, func(pw *io.PipeWriter) {
		_ = wire.WriteJSON(pw, wire.THello, execHello(f))
		_ = wire.WriteFrame(pw, wire.TCancel, nil)
	})
	if r.err == nil || r.err.Error() != "cancelled during upload" || len(r.of(wire.TRefuse)) != 0 {
		t.Fatalf("%v %q", r.err, r.types())
	}
}

func TestServeQueue(t *testing.T) {
	cfg := serveCfg(t, "")
	held, _, err := acquire(bounded(t), cfg, hello(3), func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	defer held.release()
	f := script("true")

	h := execHello(f)
	serveLiveUpload(t, cfg, h, f).refusal(t, wire.CodeBusy, "all offload slots are taken")

	h.WaitSec = 60
	start := time.Now()
	r := serveLive(t, cfg, func(pw *io.PipeWriter) {
		upload(pw, h) // the first run left the object in the store
		time.Sleep(300 * time.Millisecond)
		_ = wire.WriteFrame(pw, wire.TCancel, nil)
	})
	if r.err != nil || len(r.of(wire.TRefuse)) != 0 || len(r.of(wire.TExit)) != 0 || time.Since(start) > 5*time.Second {
		t.Fatalf("%v %q after %v", r.err, r.types(), time.Since(start))
	}
	if got := r.text(wire.TStderr); !strings.HasPrefix(got, "offload: waiting: all offload slots are taken") || strings.Count(got, "waiting") != 1 {
		t.Fatalf("%q", got)
	}
}

func TestServeRunDirectoryErrors(t *testing.T) {
	old := randName
	t.Cleanup(func() { randName = old })
	randName = func() string { return "fixed" }
	f := script("true")

	t.Run("runs is a file", func(t *testing.T) {
		cfg := serveCfg(t, "")
		write(t, filepath.Join(cfg.Base, "runs"), nil, time.Time{})
		serveLiveUpload(t, cfg, execHello(f), f).refusal(t, wire.CodeProtocol, "run directory: ")
		// Refused before any core was asked for.
		if _, err := os.Lstat(filepath.Join(cfg.Base, "locks")); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("locks: %v, want none", err)
		}
	})
	t.Run("the run directory exists", func(t *testing.T) {
		cfg := serveCfg(t, "")
		planted := filepath.Join(cfg.Base, "runs", "fixed", "tmp")
		write(t, planted, nil, time.Time{})
		serveLiveUpload(t, cfg, execHello(f), f).refusal(t, wire.CodeProtocol, "run directory: ")
		if _, err := os.Lstat(planted); err != nil {
			t.Errorf("what was in it is gone: %v", err)
		}
		allFree(t, cfg)
	})
}

func TestServeMaterialiseErrors(t *testing.T) {
	cfg := serveCfg(t, "")
	f := script("true")
	data := []byte("abc")
	if err := (store{cfg.Base}).put(hashOf(data), data); err != nil {
		t.Fatal(err)
	}
	h := execHello(f)
	h.Manifest = append(h.Manifest, wire.Entry{Path: "liar", Mode: 0o644, Size: 5, Hash: hashOf(data)})
	serveLiveUpload(t, cfg, h, f).refusal(t, wire.CodeRefused, "materialise: object for liar is 3 bytes, manifest says 5")
	allFree(t, cfg)

	// The refused object was dropped; store it again for the next case.
	if err := (store{cfg.Base}).put(hashOf(data), data); err != nil {
		t.Fatal(err)
	}
	h = execHello(f)
	h.Manifest = append(h.Manifest, wire.Entry{Path: "sub", Mode: 0o644, Size: 3, Hash: hashOf(data)})
	h.Cwd = "sub"
	serveLiveUpload(t, cfg, h).refusal(t, wire.CodeRefused, "cwd: ")
	allFree(t, cfg)
}

func TestStatusReportsAnAdmissionLockError(t *testing.T) {
	cfg := fakeConfig(t)
	if err := os.MkdirAll(filepath.Join(cfg.Base, "locks", "admission.lock"), 0o700); err != nil {
		t.Fatal(err)
	}
	s := statusText(cfg)
	if !strings.Contains(s, "admission: ") || strings.Contains(s, "core ") {
		t.Errorf("status with a broken admission lock:\n%s", s)
	}
}

func TestStatusTakesTheAdmissionLock(t *testing.T) {
	cfg := fakeConfig(t)
	locks := filepath.Join(cfg.Base, "locks")
	if err := os.MkdirAll(locks, 0o700); err != nil {
		t.Fatal(err)
	}
	adm, err := lockBlocking(filepath.Join(locks, "admission.lock"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan string, 1)
	go func() { done <- statusText(cfg) }()
	select {
	case s := <-done:
		t.Fatalf("status read the core locks while an admission was in progress:\n%s", s)
	case <-time.After(300 * time.Millisecond):
	}
	adm.release()
	select {
	case s := <-done:
		if !strings.Contains(s, "core ") {
			t.Errorf("status:\n%s", s)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("status never took the released admission lock")
	}
}
