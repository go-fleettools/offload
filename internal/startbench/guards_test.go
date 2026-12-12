package startbench

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

// runSafe is Run with a panic turned into a wrong exit status, so that a guard
// whose removal crashes the code after it fails an assertion instead of
// killing the test binary (a crash is luck, not a test of the guard).
func runSafe(t *testing.T, cfg Config) (code int) {
	t.Helper()
	defer func() {
		if p := recover(); p != nil {
			t.Logf("Run panicked: %v", p)
			code = -1
		}
	}()
	return Run(cfg)
}

// pmuSafe is the same for (*Config).pmu: a panic is reported as an error that
// is not ErrPMU.
func pmuSafe(t *testing.T, c *Config) (m map[string]map[string]float64, err error) {
	t.Helper()
	defer func() {
		if p := recover(); p != nil {
			t.Logf("pmu panicked: %v", p)
			m, err = nil, errors.New("panic")
		}
	}()
	return c.pmu()
}

func TestRunStartLoadUnreadable(t *testing.T) {
	r := newRig(t)
	a := r.script("a", "exit 0\n")
	r.specs("a", a, "b", a)
	r.cfg.LoadAvg = r.path("missing")
	if code := runSafe(t, r.cfg); code != ExitOverloaded || r.out.Len() != 0 || !strings.Contains(r.err.String(), "cannot be read:") {
		t.Fatalf("exit %d, out %q, err %q", code, r.out.String(), r.err.String())
	}
}

func TestRunBadShape(t *testing.T) {
	r := newRig(t)
	a := r.script("a", "exit 0\n")
	r.specs("a", a, "b", a)
	r.cfg.Rounds = 0
	if code := runSafe(t, r.cfg); code != ExitUsage {
		t.Errorf("no round: %d", code)
	}
	r.cfg.Rounds, r.cfg.Warmup = 1, -1
	if code := runSafe(t, r.cfg); code != ExitUsage {
		t.Errorf("negative warm-up: %d", code)
	}
	r.cfg.Warmup = 0
	if code := runSafe(t, r.cfg); code != 0 {
		t.Errorf("one round, no warm-up: %d", code)
	}
	r.specs("a", a)
	if code := runSafe(t, r.cfg); code != ExitUsage {
		t.Errorf("one command: %d", code)
	}
}

func TestPMUFailures(t *testing.T) {
	r := newRig(t)
	a := r.script("a", "exit 0\n")
	r.specs("a", a, "b", a)

	// perf deletes its output file: the counters cannot be read back
	r.cfg.Perf = r.script("perf-rm", "while [ \"$1\" != -o ]; do shift; done\nrm \"$2\"\n")
	if _, err := pmuSafe(t, &r.cfg); !errors.Is(err, ErrPMU) {
		t.Errorf("vanished output: %v", err)
	}

	// perf fails and writes nothing: the status is named
	r.cfg.Perf = r.script("perf-fail", "exit 1\n")
	if _, err := pmuSafe(t, &r.cfg); !errors.Is(err, ErrPMU) || !strings.Contains(err.Error(), "perf stat failed") {
		t.Errorf("failing perf: %v", err)
	}

	// perf succeeds but prints nothing useful: no status to name
	r.cfg.Perf = r.script("perf-empty", "exit 0\n")
	if _, err := pmuSafe(t, &r.cfg); !errors.Is(err, ErrPMU) || strings.Contains(err.Error(), "perf stat failed") {
		t.Errorf("empty output: %v", err)
	}

	// stdin cannot be opened: not a PMU condition
	cfg := r.cfg
	cfg.Stdin = r.path("missing")
	if _, err := pmuSafe(t, &cfg); err == nil || errors.Is(err, ErrPMU) || !strings.Contains(err.Error(), "missing") {
		t.Errorf("stdin: %v", err)
	}

	// no temporary directory
	t.Setenv("TMPDIR", filepath.Join(r.dir, "no-such-dir"))
	if _, err := pmuSafe(t, &r.cfg); !errors.Is(err, ErrPMU) || !strings.Contains(err.Error(), "startbench-perf-") {
		t.Errorf("temp dir: %v", err)
	}
}
