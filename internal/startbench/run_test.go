package startbench

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// rig is a fake host: load, affinity and topology files, shell-script
// commands, and a recording Pin.
type rig struct {
	t    *testing.T
	dir  string
	cfg  Config
	out  bytes.Buffer
	err  bytes.Buffer
	pins []int
}

func newRig(t *testing.T) *rig {
	if runtime.GOOS == "windows" {
		t.Skip("shell scripts")
	}
	r := &rig{t: t, dir: t.TempDir()}
	r.write("loadavg", "0.50 0.40 0.30 1/200 999\n")
	r.write("status", "Name:\tx\nCpus_allowed_list:\t2-3\n")
	r.write("cpuinfo", "model name\t: Test CPU\n")
	r.write("osrelease", "6.8.0-test\n")
	r.write("cpu2/topology/thread_siblings_list", "2-3\n")
	r.cfg = Config{
		Rounds: 4, Warmup: 1, PMURounds: 2, Seed: 5, MaxLoad: 8, Dir: r.dir,
		LoadAvg: r.path("loadavg"), Status: r.path("status"), SysCPU: r.dir,
		CPUInfo: r.path("cpuinfo"), OSRelease: r.path("osrelease"),
		Hostname: func() (string, error) { return "fakehost", nil },
		Pin:      func(cpu int) error { r.pins = append(r.pins, cpu); return nil },
		Perf:     r.script("perf-none", "exit 1\n"),
		Out:      &r.out, Err: &r.err,
	}
	return r
}

func (r *rig) path(n string) string { return filepath.Join(r.dir, n) }

func (r *rig) write(n, body string) string {
	p := r.path(n)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
		r.t.Fatal(err)
	}
	return p
}

func (r *rig) script(n, body string) string { return r.write(n, "#!/bin/sh\n"+body) }

func (r *rig) specs(kv ...string) {
	r.cfg.Specs = nil
	for i := 0; i < len(kv); i += 2 {
		r.cfg.Specs = append(r.cfg.Specs, Spec{Label: kv[i], Argv: []string{kv[i+1]}})
	}
}

func TestRunReport(t *testing.T) {
	r := newRig(t)
	a := r.script("a", "echo $GOMAXPROCS > gomaxprocs-a\n")
	b := r.script("b", "echo 2 > ignored\n") // different bytes: needs --aa
	r.specs("a", a, "b", b, "a2", a)
	r.cfg.Perf = r.script("perf-ok", `while [ "$1" != -o ]; do shift; done
printf '1000,,cycles:u,1,100.00,,\n2000,,cycles:k,1,100.00,,\n7,,page-faults,1,100.00,,\n900,,instructions:u,1,100.00,,\n' > "$2"
`)
	if code := runSafe(t, r.cfg); code != 0 {
		t.Fatalf("exit %d: %s", code, r.err.String())
	}
	out := r.out.String()
	for _, want := range []string{
		"host: fakehost", "cpu: Test CPU", "kernel: 6.8.0-test", "load: 0.50 at start, 0.50 at end (gate 8.00)",
		"seed 5", "rounds: 4 (+1 warm-up)", "pin: driver thread pinned to cpu 2; SMT sibling [3] is in the lease, neither pinned nor checked idle by this run", "A/A pairs: a/a2",
		"| a | ", "| b | ", "| a2 | ", "baseline", "A/A floor:",
		"| a | 1000 | 2000 | 7 | 900 |", "| b | 1000 | 2000 | 7 | 900 |",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if len(r.pins) != 1 || r.pins[0] != 2 {
		t.Errorf("pins %v", r.pins)
	}
	got, err := os.ReadFile(r.path("gomaxprocs-a"))
	if err != nil || string(got) != "1\n" {
		t.Errorf("the command ran with GOMAXPROCS=%q (%v)", got, err)
	}
	if strings.Contains(out, "Non-zero") {
		t.Error("no command failed")
	}
}

func TestRunBaseline(t *testing.T) {
	r := newRig(t)
	a := r.script("a", "exit 0\n")
	r.specs("x", a, "y", a)
	r.cfg.Baseline = "y"
	if code := runSafe(t, r.cfg); code != 0 || !strings.Contains(r.out.String(), "Δ vs y") {
		t.Fatalf("%d %s", code, r.out.String())
	}
	r.cfg.Baseline = "nope"
	if code := runSafe(t, r.cfg); code != ExitUsage {
		t.Fatalf("unknown baseline: %d", code)
	}
}

func TestRunNoAARefuses(t *testing.T) {
	r := newRig(t)
	r.specs("a", r.script("a", "exit 0\n"), "b", r.script("b", "exit 1\n"))
	if code := runSafe(t, r.cfg); code != ExitNoAA {
		t.Fatalf("exit %d", code)
	}
	if r.out.Len() != 0 || len(r.pins) != 0 {
		t.Fatalf("something was measured or reported: %q %v", r.out.String(), r.pins)
	}
	if !strings.Contains(r.err.String(), "no A/A control") {
		t.Fatal(r.err.String())
	}
	r.cfg.Declared = []Pair{{"a", "b"}}
	if code := runSafe(t, r.cfg); code != 0 {
		t.Fatalf("declared pair: exit %d: %s", code, r.err.String())
	}
	r.cfg.Declared = []Pair{{"a", "zz"}}
	if code := runSafe(t, r.cfg); code != ExitUsage {
		t.Fatalf("unknown label in --aa: exit %d", code)
	}
}

func TestRunUsage(t *testing.T) {
	r := newRig(t)
	a := r.script("a", "exit 0\n")
	for name, mod := range map[string]func(){
		"one command": func() { r.specs("a", a) },
		"no round":    func() { r.specs("a", a, "b", a); r.cfg.Rounds = 0 },
		"neg warmup":  func() { r.specs("a", a, "b", a); r.cfg.Warmup = -1 },
		"dup label":   func() { r.specs("a", a, "a", a) },
		"no binary":   func() { r.specs("a", a, "b", r.path("missing")) },
	} {
		r.cfg.Rounds, r.cfg.Warmup = 4, 1
		mod()
		if code := runSafe(t, r.cfg); code != ExitUsage {
			t.Errorf("%s: exit %d", name, code)
		}
	}
}

func TestRunStartLoad(t *testing.T) {
	r := newRig(t)
	a := r.script("a", "exit 0\n")
	r.specs("a", a, "b", a)
	r.write("loadavg", "8.01 1 1 1/1 1\n")
	if code := runSafe(t, r.cfg); code != ExitOverloaded || r.out.Len() != 0 || len(r.pins) != 0 {
		t.Fatalf("over the gate: exit %d, out %q", code, r.out.String())
	}
	r.write("loadavg", "8.00 1 1 1/1 1\n") // exactly at the gate is allowed
	if code := runSafe(t, r.cfg); code != 0 {
		t.Fatalf("at the gate: exit %d: %s", code, r.err.String())
	}
	r.write("loadavg", "garbage\n")
	if code := runSafe(t, r.cfg); code != ExitOverloaded {
		t.Fatalf("unreadable load: exit %d", code)
	}
	r.cfg.LoadAvg = r.path("no-such-file")
	if code := runSafe(t, r.cfg); code != ExitOverloaded {
		t.Fatalf("missing load file: exit %d", code)
	}
}

func TestRunEndLoadRefuses(t *testing.T) {
	r := newRig(t)
	// the commands themselves raise the load while they run
	a := r.script("a", "echo '99.0 1 1 1/1 1' > "+r.path("loadavg")+"\n")
	r.specs("a", a, "b", a)
	code := runSafe(t, r.cfg)
	if code != ExitLoadEnd {
		t.Fatalf("exit %d", code)
	}
	out := r.out.String()
	if !strings.Contains(out, "INVALID RUN") || strings.Contains(out, "| label |") || !strings.Contains(out, "load: 0.50 at start, 99.00 at end") {
		t.Fatalf("report:\n%s", out)
	}
	if !strings.Contains(r.err.String(), "invalid") {
		t.Fatal(r.err.String())
	}
}

func TestRunEndLoadUnreadable(t *testing.T) {
	r := newRig(t)
	a := r.script("a", "rm -f "+r.path("loadavg")+"\n")
	r.specs("a", a, "b", a)
	if code := runSafe(t, r.cfg); code != ExitLoadEnd {
		t.Fatalf("exit %d, want %d (the start gate's %d is another failure)", code, ExitLoadEnd, ExitOverloaded)
	}
	if !strings.Contains(r.err.String(), "cannot be read at the end") {
		t.Fatalf("stderr: %s", r.err.String())
	}
}

func TestRunPMUUnavailable(t *testing.T) {
	r := newRig(t)
	a := r.script("a", "exit 0\n")
	r.specs("a", a, "b", a)
	for name, perf := range map[string]string{
		"perf fails":    r.script("perf1", "exit 1\n"),
		"not supported": r.script("perf2", "while [ \"$1\" != -o ]; do shift; done\nprintf '<not supported>,,cycles:u,0,0.00,,\\n' > \"$2\"\n"),
		"no output":     r.script("perf3", "exit 0\n"),
	} {
		r.out.Reset()
		r.cfg.Perf = perf
		if code := runSafe(t, r.cfg); code != 0 {
			t.Fatalf("%s: exit %d", name, code)
		}
		out := r.out.String()
		if !strings.Contains(out, "PMU unavailable") || strings.Contains(out, "| label | cycles:u") || !strings.Contains(out, "| label | median µs") {
			t.Errorf("%s:\n%s", name, out)
		}
	}
	// perf's own complaint is kept (bounded to its tail) and printed.
	r.out.Reset()
	r.cfg.Perf = r.script("perf4", "echo 'Error: unknown event cycles:u' >&2\nhead=0\nwhile [ $head -lt 400 ]; do echo 'noise noise noise noise' >&2; head=$((head+1)); done\necho 'LAST WORDS' >&2\nexit 1\n")
	if code := runSafe(t, r.cfg); code != 0 {
		t.Fatalf("perf stderr: exit %d", code)
	}
	if out := r.out.String(); !strings.Contains(out, "perf said: ") || !strings.Contains(out, "LAST WORDS") ||
		strings.Contains(out, "unknown event") || len(out) > 4000 {
		t.Errorf("perf stderr tail:\n%s", out)
	}
	// perf absent from PATH
	r.out.Reset()
	r.cfg.Perf = ""
	t.Setenv("PATH", r.path("empty-dir"))
	if code := runSafe(t, r.cfg); code != 0 || !strings.Contains(r.out.String(), "PMU unavailable (perf is not installed)") {
		t.Fatalf("no perf: %d\n%s", code, r.out.String())
	}
}

func TestRunNonzeroAndStartFailure(t *testing.T) {
	r := newRig(t)
	bad := r.script("bad", "exit 3\n")
	r.specs("bad", bad, "bad2", bad)
	if code := runSafe(t, r.cfg); code != 0 {
		t.Fatalf("exit %d: %s", code, r.err.String())
	}
	out := r.out.String()
	if !strings.Contains(out, "Non-zero exits (no verdict for these labels): bad x5 bad2 x5") {
		t.Fatalf("5 runs each (4 + 1 warm-up):\n%s", out)
	}
	if !strings.Contains(out, "| no verdict: 5 runs exited non-zero |") ||
		strings.Contains(out, "| not measurable |") || strings.Contains(out, "| slower |") || strings.Contains(out, "| faster |") {
		t.Fatalf("a failing label got a verdict:\n%s", out)
	}
	r.write("plain", "not executable") // 0755 from write; make it unrunnable
	if err := os.Chmod(r.path("plain"), 0o644); err != nil {
		t.Fatal(err)
	}
	r.specs("a", r.path("plain"), "b", r.path("plain"))
	r.out.Reset()
	if code := runSafe(t, r.cfg); code != 1 || r.out.Len() != 0 {
		t.Fatalf("a command that cannot start: exit %d, out %q", code, r.out.String())
	}
}

func TestRunStdinAndFixtures(t *testing.T) {
	r := newRig(t)
	in := r.write("input", "payload")
	a := r.script("a", "cat > got-stdin\ncat fixture > got-fixture\n")
	r.write("fixture", "fx")
	r.specs("a", a, "b", a)
	r.cfg.Stdin = in
	if code := runSafe(t, r.cfg); code != 0 {
		t.Fatalf("exit %d: %s", code, r.err.String())
	}
	for f, want := range map[string]string{"got-stdin": "payload", "got-fixture": "fx"} {
		if b, _ := os.ReadFile(r.path(f)); string(b) != want {
			t.Errorf("%s = %q", f, b)
		}
	}
	r.cfg.Stdin = r.path("missing")
	if code := runSafe(t, r.cfg); code != 1 {
		t.Fatalf("missing stdin file: exit %d", code)
	}
}

func TestRunPinReports(t *testing.T) {
	for name, c := range map[string]struct {
		status, sib, want string
		pinErr            bool
	}{
		"sibling foreign": {"Cpus_allowed_list:\t2\n", "2-3\n", "cpu 2, SMT sibling [3] NOT owned by this run: noisy", false},
		"no sibling":      {"Cpus_allowed_list:\t2\n", "2\n", "cpu 2 (no SMT sibling)", false},
		"no topology":     {"Cpus_allowed_list:\t4\n", "", "cpu 4 (SMT siblings unknown)", false},
		"no status":       {"Name:\tx\n", "2-3\n", "not pinned: affinity unreadable", false},
		"pin refused":     {"Cpus_allowed_list:\t2-3\n", "2-3\n", "not pinned: boom", true},
	} {
		r := newRig(t)
		r.write("status", c.status)
		if c.sib == "" {
			os.RemoveAll(r.path("cpu2"))
		} else {
			r.write("cpu2/topology/thread_siblings_list", c.sib)
		}
		if c.pinErr {
			r.cfg.Pin = func(int) error { return os.ErrInvalid }
		}
		a := r.script("a", "exit 0\n")
		r.specs("a", a, "b", a)
		if code := runSafe(t, r.cfg); code != 0 {
			t.Fatalf("%s: exit %d", name, code)
		}
		want := c.want
		if c.pinErr {
			want = "not pinned: " + os.ErrInvalid.Error()
		}
		if !strings.Contains(r.out.String(), "pin: "+want) {
			t.Errorf("%s: want %q in\n%s", name, want, r.out.String())
		}
	}
}

func TestConfigDefaults(t *testing.T) {
	var c Config
	c.defaults()
	if c.LoadAvg != "/proc/loadavg" || c.Status != "/proc/self/status" || c.SysCPU != "/sys/devices/system/cpu" ||
		c.CPUInfo != "/proc/cpuinfo" || c.OSRelease != "/proc/sys/kernel/osrelease" || c.Hostname == nil || c.Pin == nil {
		t.Fatalf("%+v", c)
	}
}

func TestBuiltWith(t *testing.T) {
	// the test binary is a Go binary; a shell script is not
	exe, _ := os.Executable()
	r := newRig(t)
	got := builtWith([]Spec{{Label: "go", Argv: []string{exe}}, {Label: "sh", Argv: []string{r.script("s", "exit 0\n")}}})
	if !strings.HasPrefix(got, "go go1.") || !strings.HasSuffix(got, ", sh -") {
		t.Fatal(got)
	}
}
