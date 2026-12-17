// Not built on windows: the agent is a stub there (sys_windows.go), and these
// tests drive the real agent with POSIX file modes, locks and shell scripts.

//go:build !windows

package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-fleettools/offload/internal/wire"
)

const procStat = `cpu  100 0 50 800 50 0 0 0 0 0
cpu0 10 0 5 80 5 0 0 0 0 0
cpu1 20 0 10 60 10 0 0 0 0 0
intr 12345
cpu16 1 2 3 4
ctxt 99
`

func TestParseProcStat(t *testing.T) {
	m, err := ParseProcStat(strings.NewReader(procStat))
	if err != nil {
		t.Fatal(err)
	}
	if len(m) != 3 {
		t.Fatalf("cpus = %v", m)
	}
	if got := m[0]; got.Total != 100 || got.Busy != 15 {
		t.Errorf("cpu0 = %+v", got)
	}
	if got := m[16]; got.Total != 10 || got.Busy != 6 {
		t.Errorf("cpu16 (4 fields: idle is the 4th) = %+v", got)
	}
	if _, err := ParseProcStat(strings.NewReader("intr 1\n")); err == nil {
		t.Error("no cpu lines accepted")
	}
	if _, err := ParseProcStat(strings.NewReader("cpu0 a b c d e\n")); err == nil {
		t.Error("non numeric accepted")
	}
}

func TestBusyFractions(t *testing.T) {
	a := map[int]CPUStat{0: {Busy: 0, Total: 100}, 1: {Busy: 10, Total: 100}, 2: {Busy: 5, Total: 50}, 3: {Busy: 0, Total: 10}}
	b := map[int]CPUStat{0: {Busy: 50, Total: 200}, 1: {Busy: 10, Total: 200}, 2: {Busy: 5, Total: 50}, 4: {Busy: 1, Total: 2}}
	got := BusyFractions(a, b)
	if got[0] != 0.5 || got[1] != 0 {
		t.Errorf("fractions %v", got)
	}
	if got[2] != 1 {
		t.Errorf("a stalled counter must read as busy, got %v", got[2])
	}
	if got[4] != 1 {
		t.Errorf("a CPU absent from the first sample must read as busy, got %v", got[4])
	}
	if _, ok := got[3]; ok {
		t.Error("a CPU that vanished is not reported")
	}
}

func TestParseCPUList(t *testing.T) {
	ok := map[string][]int{"3,19": {3, 19}, "0-3,8": {0, 1, 2, 3, 8}, "5\n": {5}}
	for in, want := range ok {
		got, err := ParseCPUList(in)
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("%q = %v %v", in, got, err)
		}
	}
	for _, in := range []string{"", "a", "3-1", "-1", "1-", "0-99999999"} {
		if _, err := ParseCPUList(in); err == nil {
			t.Errorf("%q accepted", in)
		}
	}
}

func fakeSys(t *testing.T, n int, siblings func(i int) string) string {
	t.Helper()
	root := t.TempDir()
	for i := 0; i < n; i++ {
		d := filepath.Join(root, "cpu"+itoa(i), "topology")
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "thread_siblings_list"), []byte(siblings(i)+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func itoa(i int) string { return strconv.Itoa(i) }

func TestReadTopology(t *testing.T) {
	// 4 cores, hyperthreads N and N+4, like fractal's N and N+16.
	root := fakeSys(t, 8, func(i int) string {
		c := i % 4
		return itoa(c) + "," + itoa(c+4)
	})
	// itoa pads to two digits; ParseCPUList reads "03" as 3.
	topo, err := ReadTopology(root)
	if err != nil {
		t.Fatal(err)
	}
	want := [][]int{{0, 4}, {1, 5}, {2, 6}, {3, 7}}
	if len(topo) != 4 {
		t.Fatalf("topo = %v", topo)
	}
	for i := range want {
		if !slices.Equal(topo[i], want[i]) {
			t.Errorf("core %d = %v, want %v", i, topo[i], want[i])
		}
	}
	if _, err := ReadTopology(t.TempDir()); err == nil {
		t.Error("an unreadable sysfs must be an error, not an empty machine")
	}
}

func TestParseLoad1(t *testing.T) {
	if v, err := ParseLoad1(strings.NewReader("12.50 3.00 1.00 2/300 999\n")); err != nil || v != 12.5 {
		t.Errorf("%v %v", v, err)
	}
	if _, err := ParseLoad1(strings.NewReader("")); err == nil {
		t.Error("empty accepted")
	}
	if _, err := ParseLoad1(strings.NewReader("x")); err == nil {
		t.Error("garbage accepted")
	}
}

func TestIdleCores(t *testing.T) {
	topo := [][]int{{0, 4}, {1, 5}, {2, 6}, {3, 7}}
	busy := map[int]float64{0: 0.0, 4: 0.9, 1: 0.1, 5: 0.0, 2: 0.0, 6: 0.0}
	got := idleCores(topo, []int{0, 1, 2, 3}, busy, 0.25)
	// core 0: sibling 4 is busy; core 3: unknown; core 2 (0) before core 1 (0.1).
	if !slices.Equal(got, []int{2, 1}) {
		t.Errorf("idle = %v", got)
	}
	if got := idleCores(topo, []int{0}, busy, 0.25); len(got) != 0 {
		t.Errorf("busy sibling ignored: %v", got)
	}
}

func TestLockExclusive(t *testing.T) {
	p := filepath.Join(t.TempDir(), "l")
	a, err := tryLock(p)
	if err != nil || a == nil {
		t.Fatal(err)
	}
	if b, _ := tryLock(p); b != nil {
		t.Fatal("two holders")
	}
	a.release()
	b, err := tryLock(p)
	if err != nil || b == nil {
		t.Fatalf("not released: %v", err)
	}
	b.release()
}

// fakeConfig is a 4-core machine whose CPUs are all idle.
func fakeConfig(t *testing.T) Config {
	t.Helper()
	var tick atomic.Uint64
	return Config{
		Base:     t.TempDir(),
		Home:     t.TempDir(),
		Topology: [][]int{{0, 4}, {1, 5}, {2, 6}, {3, 7}},
		Stat: func() (map[int]CPUStat, error) {
			n := tick.Add(100)
			m := map[int]CPUStat{}
			for c := 0; c < 8; c++ {
				m[c] = CPUStat{Busy: 0, Total: n}
			}
			return m, nil
		},
		LoadAvg:   filepath.Join(t.TempDir(), "missing"),
		Sample:    time.Millisecond,
		Poll:      5 * time.Millisecond,
		Reserve:   1,
		IdleBelow: 0.25,
		// Plenty of room, whatever disk the tests run on; diskfree_test.go
		// lowers it.
		Free: func(string) (uint64, error) { return 1 << 40, nil },
	}
}

// bounded is a context that ends in 3 s, so that an acquire that no longer
// refuses fails an assertion instead of waiting forever.
func bounded(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func hello(cores int) *wire.Hello {
	return &wire.Hello{Version: wire.Version, Op: "test", Go: "1.27.4", Cores: cores, MaxOutput: 1 << 20}
}

func TestAcquireDistinctCoresAndReserve(t *testing.T) {
	cfg := fakeConfig(t)
	ctx := bounded(t)
	l1, code, err := acquire(ctx, cfg, hello(1), func(string) {})
	if err != nil {
		t.Fatalf("first: %d %v", code, err)
	}
	defer l1.release()
	l2, code, err := acquire(ctx, cfg, hello(2), func(string) {})
	if err != nil {
		t.Fatalf("second: %d %v", code, err)
	}
	defer l2.release()
	seen := map[int]bool{}
	for _, l := range []*lease{l1, l2} {
		for _, c := range l.cores {
			if seen[c] {
				t.Fatalf("core %d handed out twice", c)
			}
			seen[c] = true
		}
	}
	// 4 cores, 1 reserved, 3 taken: nothing left, and the refusal is "busy".
	_, code, err = acquire(ctx, cfg, hello(1), func(string) {})
	if err == nil || code != wire.CodeBusy {
		t.Fatalf("code %d err %v, want busy", code, err)
	}
	// Releasing frees the slot.
	l1.release()
	l3, code, err := acquire(ctx, cfg, hello(1), func(string) {})
	if err != nil {
		t.Fatalf("after release: %d %v", code, err)
	}
	l3.release()
}

func TestAcquireNeverAllCores(t *testing.T) {
	cfg := fakeConfig(t)
	_, code, err := acquire(bounded(t), cfg, hello(4), func(string) {})
	if err == nil || code != wire.CodeRefused {
		t.Fatalf("asking for every core: code %d err %v", code, err)
	}
}

func TestAcquireAvoid(t *testing.T) {
	cfg := fakeConfig(t)
	h := hello(2)
	h.Avoid = []int{0, 1}
	l, _, err := acquire(context.Background(), cfg, h, func(string) {})
	if err == nil {
		l.release()
		t.Fatalf("2 cores from a pool of 2 with 1 reserved must be refused, got %v", l.cores)
	}
	h.Cores = 1
	l, _, err = acquire(context.Background(), cfg, h, func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	defer l.release()
	if l.cores[0] == 0 || l.cores[0] == 1 {
		t.Errorf("avoided core %d used", l.cores[0])
	}
}

func TestAcquireBusyCPUsAreNotIdle(t *testing.T) {
	cfg := fakeConfig(t)
	var tick atomic.Uint64
	cfg.Stat = func() (map[int]CPUStat, error) {
		n := tick.Add(100)
		m := map[int]CPUStat{}
		for c := 0; c < 8; c++ {
			b := uint64(0)
			if c%4 != 3 { // only core 3 is idle
				b = n
			}
			m[c] = CPUStat{Busy: b, Total: n}
		}
		return m, nil
	}
	h := hello(1)
	l, _, err := acquire(context.Background(), cfg, h, func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	if l.cores[0] != 3 {
		t.Errorf("picked core %d, only 3 is idle", l.cores[0])
	}
	l.release()
	h.Cores = 2
	_, code, err := acquire(bounded(t), cfg, h, func(string) {})
	if err == nil || code != wire.CodeOverloaded {
		t.Errorf("code %d err %v, want overloaded", code, err)
	}
}

func TestAcquireLoadThreshold(t *testing.T) {
	cfg := fakeConfig(t)
	cfg.LoadAvg = filepath.Join(t.TempDir(), "loadavg")
	if err := os.WriteFile(cfg.LoadAvg, []byte("40.00 30.00 20.00 1/1 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h := hello(1)
	h.MaxLoad = 28
	_, code, err := acquire(bounded(t), cfg, h, func(string) {})
	if err == nil || code != wire.CodeOverloaded {
		t.Fatalf("code %d err %v", code, err)
	}
	h.MaxLoad = 0 // no threshold
	l, _, err := acquire(context.Background(), cfg, h, func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	l.release()
}

func TestAcquireWaitsThenSucceeds(t *testing.T) {
	cfg := fakeConfig(t)
	cfg.Reserve = 0
	held, _, err := acquire(context.Background(), cfg, hello(4), func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(60 * time.Millisecond)
		held.release()
	}()
	h := hello(1)
	h.WaitSec = 5
	var notified atomic.Bool
	l, _, err := acquire(context.Background(), cfg, h, func(string) { notified.Store(true) })
	if err != nil {
		t.Fatalf("queued request failed: %v", err)
	}
	l.release()
	if !notified.Load() {
		t.Error("the client was never told it was queued")
	}
}

func TestAcquireCancel(t *testing.T) {
	cfg := fakeConfig(t)
	cfg.Reserve = 0
	held, _, _ := acquire(context.Background(), cfg, hello(4), func(string) {})
	defer held.release()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	h := hello(1)
	h.WaitSec = 60
	start := time.Now()
	if _, _, err := acquire(ctx, cfg, h, func(string) {}); err == nil {
		t.Fatal("acquired a taken slot")
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("cancel was not honoured")
	}
}

func TestStorePutVerifiesHash(t *testing.T) {
	st := store{t.TempDir()}
	data := []byte("hello")
	sum := sha256.Sum256(data)
	h := hex.EncodeToString(sum[:])
	if err := st.put(strings.Repeat("0", 64), data); err == nil {
		t.Fatal("a blob stored under the wrong hash")
	}
	if st.has(strings.Repeat("0", 64)) {
		t.Fatal("wrong-hash blob is present")
	}
	if err := st.put(h, data); err != nil || !st.has(h) {
		t.Fatalf("put: %v", err)
	}
}

func TestStoreMaterializeCopies(t *testing.T) {
	st := store{t.TempDir()}
	data := []byte("body")
	sum := sha256.Sum256(data)
	h := hex.EncodeToString(sum[:])
	if err := st.put(h, data); err != nil {
		t.Fatal(err)
	}
	dest := t.TempDir()
	m := []wire.Entry{{Path: "a/b.txt", Mode: 0o644, Size: 4, Hash: h}, {Path: "run.sh", Mode: 0o755, Size: 4, Hash: h}}
	if err := st.materialize(m, dest); err != nil {
		t.Fatal(err)
	}
	// Editing the run copy must not alter the store (no hard link).
	if err := os.WriteFile(filepath.Join(dest, "a", "b.txt"), []byte("EDIT"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(st.path(h))
	if !bytes.Equal(got, data) {
		t.Fatal("the store was modified through a run copy")
	}
	if fi, err := os.Stat(filepath.Join(dest, "run.sh")); err != nil || fi.Mode()&0o100 == 0 {
		t.Errorf("exec bit: %v %v", fi, err)
	}
	// A missing object is an error, not an empty file.
	bad := []wire.Entry{{Path: "x", Mode: 0o644, Size: 1, Hash: strings.Repeat("1", 64)}}
	if err := st.materialize(bad, t.TempDir()); err == nil {
		t.Error("missing object accepted")
	}
}

func TestGC(t *testing.T) {
	base := t.TempDir()
	st := store{base}
	mk := func(body string) string {
		sum := sha256.Sum256([]byte(body))
		h := hex.EncodeToString(sum[:])
		if err := st.put(h, []byte(body)); err != nil {
			t.Fatal(err)
		}
		return h
	}
	oldH, newH := mk("old"), mk("new")
	past := time.Now().Add(-30 * 24 * time.Hour)
	if err := os.Chtimes(st.path(oldH), past, past); err != nil {
		t.Fatal(err)
	}
	runs := filepath.Join(base, "runs")
	oldRun, newRun := filepath.Join(runs, "old"), filepath.Join(runs, "new")
	for _, d := range []string{oldRun, newRun} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chtimes(oldRun, past, past); err != nil {
		t.Fatal(err)
	}
	if err := GC(base, time.Now(), DefaultGC); err != nil {
		t.Fatal(err)
	}
	if st.has(oldH) || !st.has(newH) {
		t.Errorf("objects: old=%v new=%v", st.has(oldH), st.has(newH))
	}
	if _, err := os.Stat(oldRun); err == nil {
		t.Error("stale run dir kept")
	}
	if _, err := os.Stat(newRun); err != nil {
		t.Error("fresh run dir removed")
	}
}

func TestValidateHello(t *testing.T) {
	good := hello(1)
	if err := validateHello(good); err != nil {
		t.Fatal(err)
	}
	mut := map[string]func(h *wire.Hello){
		"version":   func(h *wire.Hello) { h.Version = 9 },
		"op":        func(h *wire.Hello) { h.Op = "rm" },
		"nul arg":   func(h *wire.Hello) { h.Args = []string{"a\x00b"} },
		"env":       func(h *wire.Hello) { h.Env = map[string]string{"GOPROXY": "x"} },
		"cwd":       func(h *wire.Hello) { h.Cwd = "../x" },
		"go":        func(h *wire.Hello) { h.Go = "1.27.4; rm -rf /" },
		"cores 0":   func(h *wire.Hello) { h.Cores = 0 },
		"cores 999": func(h *wire.Hello) { h.Cores = 999 },
		"wait":      func(h *wire.Hello) { h.WaitSec = -1 },
		"output":    func(h *wire.Hello) { h.MaxOutput = 1 },
		"exec bin":  func(h *wire.Hello) { h.Op = "exec"; h.Args = []string{"/bin/sh"} },
		"exec none": func(h *wire.Hello) { h.Op = "exec" },
		"exec trav": func(h *wire.Hello) { h.Op = "exec"; h.Args = []string{".offload-bin/../x"} },
		"many args": func(h *wire.Hello) { h.Args = make([]string, maxArgs+1) },
	}
	for name, f := range mut {
		h := hello(1)
		f(h)
		if err := validateHello(h); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestBuildArgv(t *testing.T) {
	h := hello(1)
	h.Args = []string{"-count=1", "./..."}
	if got := buildArgv(h, "/go", "/tr", "/out"); !slices.Equal(got, []string{"/go", "test", "-count=1", "./..."}) {
		t.Errorf("test: %v", got)
	}
	h.Op = "bench"
	if got := buildArgv(h, "/go", "/tr", "/out"); got[2] != "-run=^$" || !slices.Contains(got, "-bench=.") {
		t.Errorf("bench: %v", got)
	}
	h.Op, h.BuildOut = "build", true
	if got := buildArgv(h, "/go", "/tr", "/out"); !slices.Equal(got[:4], []string{"/go", "build", "-o", "/out/"}) {
		t.Errorf("build: %v", got)
	}
	h.Op, h.Args = "exec", []string{".offload-bin/x.test", "-test.v"}
	if got := buildArgv(h, "/go", "/tr", "/out"); got[0] != "/tr/.offload-bin/x.test" || got[1] != "-test.v" {
		t.Errorf("exec: %v", got)
	}
}

func TestRunEnvIsBuiltFromScratch(t *testing.T) {
	t.Setenv("GH_TOKEN", "secret")
	t.Setenv("SSH_AUTH_SOCK", "/s")
	h := hello(1)
	h.Env = map[string]string{"GOEXPERIMENT": "x"}
	for _, kv := range runEnv(Config{Base: "/b", Home: "/h"}, h, "/goroot", "/run", 2) {
		if strings.Contains(kv, "secret") || strings.HasPrefix(kv, "SSH_") || strings.HasPrefix(kv, "GH_") {
			t.Errorf("leaked %q", kv)
		}
	}
}

func TestTasksetPin(t *testing.T) {
	got := TasksetPin([]int{3, 19})
	if got[len(got)-2] != "-c" || got[len(got)-1] != "3,19" {
		t.Errorf("%v", got)
	}
}

func TestStatusText(t *testing.T) {
	cfg := fakeConfig(t)
	s := statusText(cfg)
	if !strings.Contains(s, "4 physical cores") || strings.Count(s, "core ") < 4 {
		t.Errorf("status:\n%s", s)
	}
	l, _, err := acquire(context.Background(), cfg, hello(1), func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	defer l.release()
	if !strings.Contains(statusText(cfg), "OFFLOAD") {
		t.Error("a held core is not shown")
	}
}

func FuzzParseProcStat(f *testing.F) {
	f.Add(procStat)
	f.Add("cpu0 1 2 3 4 5 6 7 8 9 10 11\n")
	f.Add("cpu99999999999999999999 1 2 3 4\n")
	f.Fuzz(func(t *testing.T, s string) {
		m, err := ParseProcStat(strings.NewReader(s))
		if err != nil {
			return
		}
		for _, v := range m {
			if v.Busy > v.Total {
				t.Fatalf("busy %d > total %d", v.Busy, v.Total)
			}
		}
	})
}

func FuzzParseCPUList(f *testing.F) {
	f.Add("0-3,8")
	f.Add("3,19")
	f.Add("0-99999999")
	f.Fuzz(func(t *testing.T, s string) {
		l, err := ParseCPUList(s)
		if err == nil && len(l) > 1<<17 {
			t.Fatalf("unbounded list of %d", len(l))
		}
	})
}
