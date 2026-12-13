package startbench

import (
	"os"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// The helpers run only when this test binary is re-executed as a measured
// child (STARTBENCH_HELPER=1); in a normal run they return at once.
func helperOn() bool { return os.Getenv("STARTBENCH_HELPER") == "1" }

func TestHelperTrivial(t *testing.T) {
	if !helperOn() {
		return
	}
}

var sink []byte

func TestHelperTouch(t *testing.T) {
	if !helperOn() {
		return
	}
	touchPages(helperPages)
}

func TestUsageCellNoNegativeZero(t *testing.T) {
	for _, c := range []struct {
		v, base float64
		want    string
	}{
		{5, 5, "5 (+0)"}, {5, 5.4, "5 (+0)"}, {5, 4.6, "5 (+0)"},
		{9, 4, "9 (+5)"}, {4, 9, "4 (-5)"},
	} {
		if got := usageCell(c.v, c.base); got != c.want {
			t.Errorf("usageCell(%v, %v) = %q, want %q", c.v, c.base, got, c.want)
		}
	}
}

func TestUsageHasNoMaxRSS(t *testing.T) {
	r := &Report{Baseline: "a", Labels: []string{"a"}, Usage: map[string]Usage{"a": {Minflt: 1}}}
	var b strings.Builder
	r.renderUsage(&b)
	s := b.String()
	if strings.Contains(s, "maxrss KiB") || !strings.Contains(s, "maxrss is not reported") {
		t.Errorf("maxrss must not be a column, and the table must say why:\n%s", s)
	}
}

const helperPages = 2048 // 8 MiB: at least this many extra minor faults

func TestRunUsageMinorFaults(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("rusage fields are read on Linux only")
	}
	r := newRig(t)
	touchPages(25600) // the driver's own 100 MiB peak must not show up as the child's
	t.Setenv("STARTBENCH_HELPER", "1")
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	r.cfg.Specs = []Spec{
		{Label: "trivial", Argv: []string{self, "-test.run=^TestHelperTrivial$"}},
		{Label: "touch", Argv: []string{self, "-test.run=^TestHelperTouch$"}},
		{Label: "trivial2", Argv: []string{self, "-test.run=^TestHelperTrivial$"}},
	}
	r.cfg.Declared = []Pair{{A: "trivial", B: "trivial2"}}
	r.cfg.Baseline = "trivial"
	r.cfg.Rounds, r.cfg.Warmup = 5, 1
	if code := runSafe(t, r.cfg); code != 0 {
		t.Fatalf("exit %d: %s", code, r.err.String())
	}
	out := r.out.String()
	for _, want := range []string{"COUNTS", "not times", "| label | minflt | majflt | nvcsw | nivcsw |"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	// the touch row reads "| touch | <minflt> (+<delta>) | ..."
	var minflt, delta float64
	found := false
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, "| touch | ") && strings.Contains(l, "(+") && !strings.Contains(l, " µs") {
			f := strings.Fields(l)
			minflt, err = strconv.ParseFloat(f[3], 64)
			if err != nil {
				continue
			}
			delta, err = strconv.ParseFloat(strings.Trim(f[4], "(+)"), 64)
			found = err == nil
		}
	}
	if !found {
		t.Fatalf("no usage row for touch in:\n%s", out)
	}
	if delta < helperPages/2 || minflt <= delta {
		t.Errorf("touching %d pages gave %.0f minor faults, %+.0f over the trivial child", helperPages, minflt, delta)
	}
}

func TestUsageNotAvailableIsNA(t *testing.T) {
	r := &Report{Baseline: "a", Labels: []string{"a", "b"}, Usage: map[string]Usage{}}
	var b strings.Builder
	r.renderUsage(&b)
	s := b.String()
	if !strings.Contains(s, "| a | n/a | n/a | n/a | n/a |") || !strings.Contains(s, "| b | n/a | n/a | n/a | n/a |") {
		t.Errorf("unavailable usage must read n/a, never 0:\n%s", s)
	}
	if strings.Contains(s, "| 0 ") {
		t.Errorf("fabricated zero:\n%s", s)
	}
}

func TestUsageBaselineUnavailableDelta(t *testing.T) {
	r := &Report{Baseline: "a", Labels: []string{"a", "b"}, Usage: map[string]Usage{"b": {Minflt: 7}}}
	var b strings.Builder
	r.renderUsage(&b)
	if !strings.Contains(b.String(), "| b | 7 (Δ n/a) |") || !strings.Contains(b.String(), "| a | n/a |") {
		t.Errorf("%s", b.String())
	}
}

func TestMedianUsage(t *testing.T) {
	m, ok := MedianUsage([]Usage{{Minflt: 1, Nvcsw: 2}, {Minflt: 9, Nvcsw: 8}, {Minflt: 5, Nvcsw: 4}})
	if !ok || m.Minflt != 5 || m.Nvcsw != 4 {
		t.Errorf("%+v", m)
	}
	defer func() {
		if p := recover(); p != nil {
			t.Errorf("no runs must report ok=false, not panic: %v", p)
		}
	}()
	if _, ok := MedianUsage(nil); ok {
		t.Error("no runs has no median")
	}
}

func TestRunUsageSeam(t *testing.T) {
	r := newRig(t)
	a := r.script("a", "exit 0\n")
	r.specs("x", a, "y", a)
	r.cfg.Baseline = "x"
	r.cfg.UsageOf = func(*os.ProcessState) (Usage, bool) { return Usage{Minflt: 100}, true }
	if code := runSafe(t, r.cfg); code != 0 {
		t.Fatalf("exit %d: %s", code, r.err.String())
	}
	if !strings.Contains(r.out.String(), "| x | 100 | 0 | 0 | 0 |") || !strings.Contains(r.out.String(), "| y | 100 (+0) |") {
		t.Errorf("%s", r.out.String())
	}
	// a round without usage makes the label n/a, not a median of the others
	r.out.Reset()
	calls := 0
	r.cfg.UsageOf = func(*os.ProcessState) (Usage, bool) { calls++; return Usage{Minflt: 5}, calls != 6 }
	if code := runSafe(t, r.cfg); code != 0 {
		t.Fatalf("exit %d: %s", code, r.err.String())
	}
	if got := strings.Count(r.out.String(), "n/a"); got < 5 {
		t.Errorf("one label must read n/a (got %d):\n%s", got, r.out.String())
	}
}
