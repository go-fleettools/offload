package startbench

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/go-fleettools/offload/internal/agent"
)

// Config is one measurement. Zero values of the host-file fields read the real
// files of the machine; tests point them at fixtures.
type Config struct {
	Specs     []Spec // Argv[0] is the path of the binary
	Baseline  string // "" = the first label
	Declared  []Pair // --aa
	Warmup    int
	Rounds    int
	PMURounds int
	Seed      uint64
	MaxLoad   float64
	Copies    int    // byte-identical copies of every program, measured as separate labels (<= 1: one)
	Runs      int    // whole interleaved measurements, judged as one (<= 1: one)
	CopyDir   string // where the copies are made; "" = next to the first program
	Stdin     string // file fed to every run; "" = the null device
	Dir       string // working directory of the commands
	Out, Err  io.Writer

	LoadAvg, Status, SysCPU, CPUInfo, OSRelease string
	Hostname                                    func() (string, error)
	Pin                                         func(cpu int) error // nil = sched_setaffinity
	Perf                                        string              // perf program; "" = look it up in PATH

	// PMUSudo reads the counters through `sudo -n perf stat`, the measured
	// program dropped back to the invoking user by setpriv. Sudo, Setpriv and
	// EnvProg override the programs looked up in PATH (tests use fakes).
	PMUSudo                bool
	Sudo, Setpriv, EnvProg string

	UsageOf func(*os.ProcessState) (Usage, bool) // nil = the wait4 rusage of the platform

	creationOrder []string           // labels of the copies in the order copySpecs created them
	usage         map[string][]Usage // wait4 rusage of every timed round, per label; filled by measure
}

func (c *Config) defaults() {
	set := func(p *string, v string) {
		if *p == "" {
			*p = v
		}
	}
	set(&c.LoadAvg, "/proc/loadavg")
	set(&c.Status, "/proc/self/status")
	set(&c.SysCPU, "/sys/devices/system/cpu")
	set(&c.CPUInfo, "/proc/cpuinfo")
	set(&c.OSRelease, "/proc/sys/kernel/osrelease")
	if c.Hostname == nil {
		c.Hostname = os.Hostname
	}
	if c.Pin == nil {
		c.Pin = setAffinity
	}
}

func (c *Config) usageOf(ps *os.ProcessState) (Usage, bool) {
	if c.UsageOf != nil {
		return c.UsageOf(ps)
	}
	return usageOf(ps)
}

func sha256File(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:]), nil
}

func readLoad(path string) (float64, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	return agent.ParseLoad1(f)
}

// childEnv is the environment of a measured command: the caller's, with
// GOMAXPROCS=1 (one core is pinned, so a Go runtime must not start more Ps).
func childEnv(env []string) []string {
	out := make([]string, 0, len(env)+1)
	for _, e := range env {
		if !strings.HasPrefix(e, "GOMAXPROCS=") {
			out = append(out, e)
		}
	}
	return append(out, "GOMAXPROCS=1")
}

// first returns the first non-empty line of the file (or what is after key in
// it), "unknown" when unreadable.
func fileValue(path, key string) string {
	b, _ := os.ReadFile(path) // unreadable reads as empty: "unknown"
	for _, l := range strings.Split(string(b), "\n") {
		if key == "" {
			if t := strings.TrimSpace(l); t != "" {
				return t
			}
			continue
		}
		if k, v, ok := strings.Cut(l, ":"); ok && strings.TrimSpace(k) == key {
			return strings.TrimSpace(v)
		}
	}
	return "unknown"
}

// Run measures cfg and writes the report. It returns the exit status: 0, or
// ExitUsage, ExitOverloaded, ExitNoAA, ExitLoadEnd, or 1 for a command that
// cannot start.
func Run(cfg Config) int {
	cfg.defaults()
	fail := func(code int, format string, a ...any) int {
		fmt.Fprintf(cfg.Err, "startbench: "+format+"\n", a...)
		return code
	}
	if cfg.Rounds < 1 || cfg.Warmup < 0 || len(cfg.Specs) < 2 {
		return fail(ExitUsage, "need at least two commands and one round")
	}
	copies, runs := max(cfg.Copies, 1), max(cfg.Runs, 1)
	if err := CheckCopies(len(cfg.Specs), copies); err != nil {
		return fail(ExitUsage, "%v", err)
	}
	labels := make([]string, len(cfg.Specs))
	hashes := map[string]string{} // variant -> sha256 of its program
	keys := map[string]string{}   // variant -> PairKey: same program AND same arguments
	for i, s := range cfg.Specs {
		if slices.Contains(labels[:i], s.Label) {
			return fail(ExitUsage, "label %q is used twice", s.Label)
		}
		labels[i] = s.Label
		h, err := sha256File(s.Argv[0])
		if err != nil {
			return fail(ExitUsage, "%v", err)
		}
		hashes[s.Label] = h
		keys[s.Label] = PairKey(h, s.Argv[1:])
	}
	pairs, err := PairsFor(labels, keys, cfg.Declared, copies)
	if err != nil {
		if errors.Is(err, ErrNoAA) {
			return fail(ExitNoAA, "%v", err)
		}
		return fail(ExitUsage, "%v", err)
	}
	baseline := cfg.Baseline
	if baseline == "" {
		baseline = labels[0]
	}
	if !slices.Contains(labels, baseline) {
		return fail(ExitUsage, "--baseline %q is not a label", baseline)
	}

	load0, err := readLoad(cfg.LoadAvg)
	if err != nil {
		return fail(ExitOverloaded, "the host's load cannot be read: %v", err)
	}
	if load0 > cfg.MaxLoad {
		return fail(ExitOverloaded, "load %.2f is above the gate %.2f; nothing was measured", load0, cfg.MaxLoad)
	}

	host, _ := cfg.Hostname()
	cpuModel, kernel := fileValue(cfg.CPUInfo, "model name"), fileValue(cfg.OSRelease, "")
	pin := cfg.pin()
	built := builtWith(cfg.Specs)

	var (
		perRun   [][]string // per run, the verdict of every variant but the baseline
		runLines []string
		others   []string
	)
	for _, l := range labels {
		if l != baseline {
			others = append(others, l)
		}
	}
	for run := 1; run <= runs; run++ {
		// run 1 keeps the seed given, so --seed replays a single run exactly
		rc := cfg
		rc.Seed = cfg.Seed + uint64(run-1)*0x9e3779b97f4a7c15
		if run > 1 {
			if load0, err = readLoad(cfg.LoadAvg); err != nil {
				return fail(ExitOverloaded, "the host's load cannot be read: %v", err)
			}
			if load0 > cfg.MaxLoad {
				return fail(ExitOverloaded, "load %.2f is above the gate %.2f before run %d", load0, cfg.MaxLoad, run)
			}
		}
		specs, cleanup, err := rc.copySpecs(run, copies, hashes)
		if err != nil {
			return fail(1, "%v", err)
		}
		rc.Specs = specs
		rl := ExpandLabels(labels, copies)
		rep := &Report{Seed: rc.Seed, Warmup: cfg.Warmup, Rounds: cfg.Rounds, Baseline: baseline,
			Gate: cfg.MaxLoad, Load0: load0, Pairs: pairs, Labels: rl, Variants: labels, Copies: copies, CreationOrder: rc.creationOrder, RunNo: run, Runs: runs, Host: host, CPUModel: cpuModel, Kernel: kernel, Go: runtime.Version(),
			Pin: pin, Built: built}

		times, nonzero, err := rc.measure()
		if err != nil {
			cleanup()
			return fail(1, "%v", err)
		}
		rep.Nonzero = nonzero
		rep.Samples = map[string][]time.Duration{}
		rep.Usage = map[string]Usage{}
		for i, l := range rl {
			// a label missing any round's usage is n/a, never a median of the rest
			if len(rc.usage[l]) == len(times[i]) {
				if m, ok := MedianUsage(rc.usage[l]); ok {
					rep.Usage[l] = m
				}
			}
			rep.Stats = append(rep.Stats, Summarize(l, times[i]))
			rep.Samples[l] = times[i]
		}
		if run == runs {
			rep.PMU, rep.PMUErr = rc.pmu()
			rep.PMUVia = rc.pmuVia()
		} else {
			rep.NoPMU = true
		}
		cleanup()

		load1, err := readLoad(cfg.LoadAvg)
		if err != nil {
			return fail(ExitLoadEnd, "the host's load cannot be read at the end, so the run cannot be shown valid: %v", err)
		}
		rep.Load1 = load1
		io.WriteString(cfg.Out, rep.Render())
		if load1 > cfg.MaxLoad {
			return fail(ExitLoadEnd, "load at the end %.2f is above the gate %.2f: the run is invalid", load1, cfg.MaxLoad)
		}
		var vs []string
		for _, v := range rep.Verdicts() {
			vs = append(vs, v.Verdict)
		}
		perRun = append(perRun, vs)
		runLines = append(runLines, RunLine(run, rc.Seed, others, vs))
	}
	if runs > 1 {
		fmt.Fprintf(cfg.Out, "\n## combined verdict (%d runs)\n\n", runs)
		for _, l := range runLines {
			fmt.Fprintf(cfg.Out, "- %s\n", l)
		}
		fmt.Fprintf(cfg.Out, "\n%s\n", CombinedLine(baseline, others, perRun))
	}
	return 0
}

// pin binds this thread, and so every command it starts, to one CPU of the
// lease and describes what happened. It never fails the run: a header that
// says "not pinned" is the honest answer on a host without the topology files.
func (c *Config) pin() string {
	allowed, err := allowedCPUs(c.Status)
	if err != nil || len(allowed) == 0 {
		return "not pinned: affinity unreadable"
	}
	sib, err := siblings(c.SysCPU, slices.Min(allowed))
	if err != nil {
		sib = nil
	}
	cpu, owned, others := chooseCPU(allowed, sib)
	runtime.LockOSThread() // never unlocked: the pinned thread ends with its goroutine
	if err := c.Pin(cpu); err != nil {
		return fmt.Sprintf("not pinned: %v", err)
	}
	switch {
	case len(sib) == 0:
		return fmt.Sprintf("cpu %d (SMT siblings unknown)", cpu)
	case len(others) == 0:
		return fmt.Sprintf("cpu %d (no SMT sibling)", cpu)
	case !owned:
		return fmt.Sprintf("cpu %d, SMT sibling %v NOT owned by this run: noisy", cpu, others)
	}
	return fmt.Sprintf("driver thread pinned to cpu %d; SMT sibling %v is in the lease, neither pinned nor checked idle by this run", cpu, others)
}

func (c *Config) command(s Spec) (*exec.Cmd, func(), error) {
	in := c.Stdin
	if in == "" {
		in = os.DevNull
	}
	fin, err := os.Open(in)
	if err != nil {
		return nil, nil, err
	}
	cmd := exec.Command(s.Argv[0], s.Argv[1:]...)
	cmd.Dir = c.Dir
	cmd.Env = childEnv(os.Environ())
	cmd.Stdin = fin // a nil Stdout and Stderr are the null device
	return cmd, func() { fin.Close() }, nil
}

// measure runs the warm-up rounds, dropped, then the timed rounds, each in the
// order Schedule gives. It returns each label's wall times and, per label, the
// number of runs that exited non-zero.
func (c *Config) measure() ([][]time.Duration, map[string]int, error) {
	times := make([][]time.Duration, len(c.Specs))
	nonzero := map[string]int{}
	c.usage = map[string][]Usage{}
	for r, ord := range Schedule(c.Seed, len(c.Specs), c.Warmup+c.Rounds) {
		for _, i := range ord {
			cmd, done, err := c.command(c.Specs[i])
			if err != nil {
				return nil, nil, err
			}
			t0 := time.Now()
			err = cmd.Run()
			d := time.Since(t0)
			done()
			u, uok := c.usageOf(cmd.ProcessState) // after the timed window
			var ee *exec.ExitError
			switch {
			case errors.As(err, &ee):
				nonzero[c.Specs[i].Label]++
			case err != nil:
				return nil, nil, fmt.Errorf("%s: %w", c.Specs[i].Label, err)
			}
			if r >= c.Warmup {
				times[i] = append(times[i], d)
				if uok {
					c.usage[c.Specs[i].Label] = append(c.usage[c.Specs[i].Label], u)
				}
			}
		}
	}
	return times, nonzero, nil
}

// pmu reads the counters of every label under perf stat, after the timing so
// perf's own cost never touches the wall times. It returns, per label, the
// median of each event, or the reason there is none.
func (c *Config) pmu() (map[string]map[string]float64, error) {
	perf := c.Perf
	if perf == "" {
		p, err := exec.LookPath("perf")
		if err != nil {
			return nil, fmt.Errorf("%w: perf is not installed", ErrPMU)
		}
		perf = p
	}
	rounds := max(c.PMURounds, 1)
	vals := map[string]map[string][]float64{}
	for _, ord := range Schedule(c.Seed+1, len(c.Specs), rounds) {
		for _, i := range ord {
			s := c.Specs[i]
			got, err := c.perfOnce(perf, s)
			if err != nil {
				return nil, err
			}
			if vals[s.Label] == nil {
				vals[s.Label] = map[string][]float64{}
			}
			for ev, v := range got {
				vals[s.Label][ev] = append(vals[s.Label][ev], v)
			}
		}
	}
	out := map[string]map[string]float64{}
	for l, evs := range vals {
		out[l] = map[string]float64{}
		for ev, v := range evs {
			out[l][ev] = MedianOf(v)
		}
	}
	return out, nil
}

func (c *Config) perfOnce(perf string, s Spec) (map[string]float64, error) {
	// created here, by the invoking user (0600): under --pmu-sudo root's perf
	// truncates and writes this very file, which stays the user's
	f, err := os.CreateTemp("", "startbench-perf-*")
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrPMU, err)
	}
	name := f.Name()
	f.Close()
	defer os.Remove(name)
	argv := append([]string{perf, "stat", "-x,", "-e", strings.Join(PerfEvents, ","), "-o", name, "--"}, s.Argv...)
	if c.PMUSudo {
		t, err := c.sudoTools(os.Getuid())
		if err != nil {
			return nil, err
		}
		argv = c.sudoArgv(t, perf, name, s.Argv)
	}
	cmd, done, err := c.command(Spec{Label: s.Label, Argv: argv})
	if err != nil {
		return nil, err
	}
	defer done()
	if c.PMUSudo {
		cmd.Env = []string{"PATH=" + childPath} // sudo resets it anyway; the caller's is not passed on
	}
	var tail tailBuf
	cmd.Stderr = &tail
	// perf's exit status is the command's; only its counters matter here.
	runErr := cmd.Run()
	said := func(err error) error {
		if s := tail.String(); s != "" {
			return fmt.Errorf("%w; perf said: %s", err, s)
		}
		return err
	}
	if c.PMUSudo && runErr != nil && strings.Contains(tail.String(), "sudo:") {
		return nil, fmt.Errorf("%w: sudo -n refused: %s", ErrPMU, tail.String())
	}
	if c.PMUSudo {
		if err := readable(name); err != nil {
			return nil, said(fmt.Errorf("%w: perf's output file is not readable by uid %d (root recreated it?): %v", ErrPMU, os.Getuid(), err))
		}
	}
	r, err := os.Open(name)
	if err != nil {
		return nil, said(fmt.Errorf("%w: %v", ErrPMU, err))
	}
	defer r.Close()
	got, err := ParsePerf(r)
	if err != nil {
		if runErr != nil && errors.Is(err, ErrPMU) {
			return nil, said(fmt.Errorf("%w: perf stat failed: %v", ErrPMU, runErr))
		}
		return nil, said(err)
	}
	return got, nil
}

// tailMax bounds what is kept of perf's standard error.
const tailMax = 512

// tailBuf keeps the last tailMax bytes written to it.
type tailBuf struct{ b []byte }

func (t *tailBuf) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if len(t.b) > tailMax {
		t.b = append([]byte(nil), t.b[len(t.b)-tailMax:]...)
	}
	return len(p), nil
}

// String is the tail on one line.
func (t *tailBuf) String() string { return strings.Join(strings.Fields(string(t.b)), " ") }
