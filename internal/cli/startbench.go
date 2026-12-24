package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/go-fleettools/offload/internal/client"
	"github.com/go-fleettools/offload/internal/perfstat"
	"github.com/go-fleettools/offload/internal/startbench"
	"github.com/go-fleettools/offload/internal/tree"
	"github.com/go-fleettools/offload/internal/wire"
	"github.com/go-hamadryad/hamadryad/cobra"
)

// elfCheck refuses a program the host cannot run; tests replace it.
var elfCheck = checkLinuxAMD64

var safeProg = regexp.MustCompile(`^[A-Za-z0-9._+/_-]+$`)

// hostOS is the platform the client runs on; a test replaces it.
var hostOS = runtime.GOOS

// posixOnly refuses startbench on Windows, before anything touches the file
// system: the launcher it writes is an sh script, the host half is driven by sh
// scripts and pinned with taskset, and the counters come from perf.
func posixOnly() error {
	if hostOS == "windows" {
		return fail(wire.CodeUsage, "startbench is POSIX-only and is refused on Windows: it needs a POSIX shell launcher (sh-script drivers, taskset, perf)")
	}
	return nil
}

const startbenchLong = `Time the start-up of several linux/amd64 programs on one exclusive core of the
host, interleaved, with an A/A control.

  offload startbench [flags] label=program [args...] label=program [args...] ...

Every program (and --file fixture) is shipped; no module is needed. The
commands run with GOMAXPROCS=1; the driver thread is pinned to one CPU of the
lease (its SMT sibling is in the lease too, but is neither pinned nor checked
idle), with the working directory holding the --file fixtures.
Warm-up rounds are dropped; every other round runs the labels in a fresh
shuffled order (the seed is printed; --seed replays it). Per label: median,
p10 and p90 in microseconds, then the difference from --baseline.

--copies N (default 3, min 1, max 64, and at most 256 copy files over all
variants): a file has a bias of its own (its place in the
page cache and in memory), which one file per variant cannot see. Every program
is made into N byte-identical copies under distinct names on the host (fresh in
every run), measured as separate labels name#1..name#N; copy k of a variant is
compared with copy k of the baseline, and the variant gets ONE verdict, "faster"
or "slower" only when all copies agree in sign and each clears the A/A floor,
"not measurable" otherwise. --runs R (default 1) repeats the whole interleaved
measurement R times in one invocation (a fresh seed each, the first is --seed)
and prints, after the per-run reports, one line per run and a combined verdict
"combined vs BASE over R runs: V faster (R/R runs agree), ...": faster or slower
only when every run says so.

An A/A control is mandatory: two labels running the same binary (same sha256)
AND the same arguments (prog --help and prog --version are not twins), or a
declared pair (--aa a,b) such as the same sources rebuilt. With --copies >= 2 the
copies of one variant are such twins. The floor is
the 95th percentile of the median difference of 1000 seeded bootstrap draws
from the pair's pooled rounds, never below the twins' observed gap; a
difference not above it is "not measurable", never a gain. A label whose
commands exit non-zero gets no verdict. perf stat
(cycles:u, cycles:k, page-faults, instructions:u) follows when the host has a
PMU, "PMU unavailable" otherwise. With --pmu-sudo the counters are read by
"sudo -n WRAPPER -- PROGRAM", WRAPPER being the root-owned offload-perfstat
(cmd/offload-perfstat, default /usr/local/libexec/offload-perfstat), the only
program sudoers needs to allow: it runs /usr/bin/perf with a fixed event list,
and drops the measured program to the invoking user (no-new-privs, no
capabilities, environment GOMAXPROCS and PATH only, no inherited descriptor). A
refusal by sudo -n is reported as "PMU unavailable" and never waits for a
password. The wrapper chain is counted in every label alike: absolute counts include it, only the
differences between labels are meaningful. A table of the child's wait4 resource usage
(median minflt, majflt, nvcsw, nivcsw, and the difference from
--baseline; counts, not times; no maxrss, which wait4 reports as the driver's) is always given, "n/a" where unreadable.

POSIX hosts only; refused on Windows.

Exit status: 78 no A/A pair (nothing measured), 72 host over --max-load at the
start, 79 over it at the end or unreadable then (the run is invalid), 64 usage, plus offload's
usual 71..77.`

func addStartbench(root *cobra.Command, d Deps) {
	var (
		host, goVer, agentBin, wait, baseline, stdin string
		maxLoad                                      string
		files, aa                                    []string
		warmup, rounds, copies, runs                 int
		seed                                         uint64
		verbose, pmuSudo                             bool
		pmuWrapper                                   string
	)
	c := &cobra.Command{
		Use:           "startbench [flags] label=program [args...] ...",
		Short:         "Start-up time of several programs, interleaved on one exclusive core, with an A/A control",
		Long:          startbenchLong,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := posixOnly(); err != nil {
				return err
			}
			var oa []string
			add := func(k, v string) {
				if v != "" {
					oa = append(oa, "--"+k, v)
				}
			}
			if cmd.Flags().Changed("host") {
				oa = append(oa, "--host", host) // --host "" stays an error
			}
			add("go", goVer)
			add("agent-binary", agentBin)
			add("wait", wait)
			add("max-load", maxLoad)
			if verbose {
				oa = append(oa, "-v")
			}
			o, _, err := ParseOptions(oa, d.Getenv)
			if err != nil {
				return fail(wire.CodeUsage, "%v", err)
			}
			if !cmd.Flags().Changed("seed") {
				seed = uint64(time.Now().UnixNano())
			}
			sb := sbArgs{specs: args, files: files, stdin: stdin, aa: aa, baseline: baseline,
				warmup: warmup, rounds: rounds, copies: copies, runs: runs, seed: seed, maxLoad: o.MaxLoad, pmuSudo: pmuSudo, pmuWrapper: pmuWrapper}
			if copies < 1 || runs < 1 {
				return fail(wire.CodeUsage, "--copies and --runs must be at least 1")
			}
			if err := startbench.CheckCopies(len(args), copies); err != nil {
				return fail(wire.CodeUsage, "%v", err)
			}
			if sb.dir, err = d.Getwd(); err != nil {
				return fail(wire.CodeUsage, "%v", err)
			}
			return runStartbench(cmd, d, o, sb)
		},
	}
	f := c.Flags()
	f.StringVar(&host, "host", "", `ssh host (default $OFFLOAD_HOST, else one picked from the pool, see offload test --help; --pmu-sudo needs one named)`)
	f.StringVar(&maxLoad, "max-load", "", "refuse when the host's 1-minute load is above X, at the start and at the end (default 28)")
	f.StringVar(&wait, "wait", "", "how long to queue for an idle core (default 2m)")
	f.StringVar(&goVer, "go", "", "toolchain on the host")
	f.StringVar(&agentBin, "agent-binary", "", "install this linux/amd64 offload as the agent (development)")
	f.BoolVarP(&verbose, "verbose", "v", false, "report the core, queueing and run time")
	f.StringArrayVar(&files, "file", nil, "fixture shipped into the commands' working directory (repeatable)")
	f.StringVar(&stdin, "stdin", "", "file fed to every command's standard input (default /dev/null)")
	f.StringVar(&baseline, "baseline", "", "label the differences are taken from (default the first)")
	f.BoolVar(&pmuSudo, "pmu-sudo", false, "read the PMU counters through sudo -n and the root wrapper offload-perfstat (for hosts with kernel.perf_event_paranoid > 1; needs the one NOPASSWD rule for the wrapper, see the README); the measured program runs as the invoking user")
	f.StringVar(&pmuWrapper, "pmu-wrapper", perfstat.DefaultPath, "absolute path of the root wrapper on the host (--pmu-sudo)")
	f.IntVar(&warmup, "warmup", 5, "warm-up rounds, dropped")
	f.IntVar(&rounds, "rounds", 200, "measured rounds")
	f.IntVar(&copies, "copies", 3, fmt.Sprintf("byte-identical copies of every program, interleaved as labels name#1..#N; a variant is faster or slower only when all copies agree (min 1, max %d, at most %d copy files in all)", startbench.MaxCopies, startbench.MaxCopyFiles))
	f.IntVar(&runs, "runs", 1, "repeat the whole interleaved measurement R times, with fresh copies, and judge the runs as one verdict (min 1)")
	f.Uint64Var(&seed, "seed", 0, "seed of the shuffled order (default: time; printed in the report)")
	f.StringArrayVar(&aa, "aa", nil, "declare two labels an A/A pair, a,b (repeatable)")
	root.AddCommand(c)

	var (
		binDir, dStdin, dBaseline, dRoot string
		dRounds, dWarmup, dPMU           int
		dCopies, dRuns                   int
		dSudo                            bool
		dWrapper                         string
		dSeed                            uint64
		dLoad                            float64
		dAA                              []string
	)
	r := &cobra.Command{
		Use:           "startbench-run",
		Short:         "The host half of startbench (not for humans)",
		Hidden:        true,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			// Abs fails only when the working directory is gone; the files are
			// then not found and the run says so.
			abs, _ := filepath.Abs(binDir)
			cfg := startbench.Config{
				Baseline: dBaseline, Copies: dCopies, Runs: dRuns, Warmup: dWarmup, Rounds: dRounds, PMURounds: dPMU, PMUSudo: dSudo, Wrapper: dWrapper,
				Seed: dSeed, MaxLoad: dLoad, Out: cmd.OutOrStdout(), Err: cmd.ErrOrStderr(),
				Dir: filepath.Join(abs, "files"),
				// where the host's /proc and /sys are (tests point it at a fixture)
				LoadAvg: filepath.Join(dRoot, "proc/loadavg"), Status: filepath.Join(dRoot, "proc/self/status"),
				SysCPU: filepath.Join(dRoot, "sys/devices/system/cpu"), CPUInfo: filepath.Join(dRoot, "proc/cpuinfo"),
				OSRelease: filepath.Join(dRoot, "proc/sys/kernel/osrelease"),
			}
			if dStdin != "" {
				cfg.Stdin = filepath.Join(abs, dStdin)
			}
			for _, s := range dAA {
				p, err := startbench.ParsePair(s)
				if err != nil {
					return fail(wire.CodeUsage, "%v", err)
				}
				cfg.Declared = append(cfg.Declared, p)
			}
			for _, a := range args {
				s, err := startbench.ParseSpec(a)
				if err != nil {
					return fail(wire.CodeUsage, "%v", err)
				}
				s.Argv[0] = filepath.Join(abs, s.Argv[0])
				cfg.Specs = append(cfg.Specs, s)
			}
			if err := os.MkdirAll(cfg.Dir, 0o755); err != nil {
				return fail(wire.CodeUsage, "%v", err)
			}
			if code := startbench.Run(cfg); code != 0 {
				return &ExitError{Code: code} // Run has said why
			}
			return nil
		},
	}
	rf := r.Flags()
	rf.StringVar(&binDir, "bin-dir", "", "directory holding the shipped files")
	rf.StringVar(&dRoot, "root", "/", "root of the host's /proc and /sys (tests)")
	_ = rf.MarkHidden("root")
	rf.StringVar(&dStdin, "stdin", "", "stdin file, relative to --bin-dir")
	rf.StringVar(&dBaseline, "baseline", "", "baseline label")
	rf.IntVar(&dRounds, "rounds", 200, "measured rounds")
	rf.IntVar(&dWarmup, "warmup", 5, "warm-up rounds")
	rf.IntVar(&dCopies, "copies", 1, "copies of every program")
	rf.IntVar(&dRuns, "runs", 1, "repeated measurements")
	rf.IntVar(&dPMU, "pmu-rounds", 20, "perf stat rounds per label")
	rf.BoolVar(&dSudo, "pmu-sudo", false, "read the counters through sudo -n and the root wrapper")
	rf.StringVar(&dWrapper, "pmu-wrapper", perfstat.DefaultPath, "absolute path of the root wrapper")
	rf.Uint64Var(&dSeed, "seed", 0, "seed")
	rf.Float64Var(&dLoad, "max-load", 28, "load gate")
	rf.StringArrayVar(&dAA, "aa", nil, "declared A/A pair")
	root.AddCommand(r)
}

type sbArgs struct {
	specs, files, aa     []string
	stdin, baseline, dir string
	warmup, rounds       int
	copies, runs         int
	pmuSudo              bool
	pmuWrapper           string
	seed                 uint64
	maxLoad              float64
}

// runStartbench prepares everything that can be refused without a host (the
// A/A control first), ships the programs behind a launcher and runs the
// driver on one exclusive core.
func runStartbench(cmd *cobra.Command, d Deps, o *Options, a sbArgs) error {
	if len(a.specs) < 2 || a.rounds < 1 || a.warmup < 0 {
		return fail(wire.CodeUsage, "startbench needs at least two label=program commands and --rounds >= 1")
	}
	var declared []startbench.Pair
	for _, s := range a.aa {
		p, err := startbench.ParsePair(s)
		if err != nil {
			return fail(wire.CodeUsage, "%v", err)
		}
		declared = append(declared, p)
	}
	var (
		labels  []string
		keys    = map[string]string{} // label -> same program AND same arguments
		shipped = map[string]string{} // local path -> name under .offload-bin
		extras  []client.Extra
		driver  []string
	)
	for _, raw := range a.specs {
		s, err := startbench.ParseSpec(raw)
		if err != nil {
			return fail(wire.CodeUsage, "%v", err)
		}
		for _, l := range labels {
			if l == s.Label {
				return fail(wire.CodeUsage, "label %q is used twice", l)
			}
		}
		bin := s.Argv[0]
		if !filepath.IsAbs(bin) {
			bin = filepath.Join(a.dir, bin)
		}
		if err := elfCheck(bin); err != nil {
			return fail(wire.CodeUsage, "%v (build it with GOOS=linux GOARCH=amd64)", err)
		}
		hash, _, err := tree.HashFile(bin)
		if err != nil {
			return fail(wire.CodeUsage, "%v", err)
		}
		name, ok := shipped[bin]
		if !ok {
			name = fmt.Sprintf("bin-%d-%s", len(shipped), safeName(filepath.Base(bin)))
			shipped[bin] = name
			extras = append(extras, client.Extra{Name: name, Abs: bin})
		}
		labels = append(labels, s.Label)
		keys[s.Label] = startbench.PairKey(hash, s.Argv[1:])
		driver = append(driver, s.Label+"="+strings.Join(append([]string{name}, s.Argv[1:]...), " "))
	}
	if _, err := startbench.PairsFor(labels, keys, declared, max(a.copies, 1)); err != nil {
		if errors.Is(err, startbench.ErrNoAA) {
			return fail(startbench.ExitNoAA, "%v", err)
		}
		return fail(wire.CodeUsage, "%v", err)
	}
	if a.baseline != "" && !contains(labels, a.baseline) {
		return fail(wire.CodeUsage, "--baseline %q is not a label", a.baseline)
	}

	seen := map[string]bool{}
	for _, f := range a.files {
		abs := f
		if !filepath.IsAbs(abs) {
			abs = filepath.Join(a.dir, f)
		}
		st, err := os.Stat(abs)
		if err != nil || !st.Mode().IsRegular() {
			return fail(wire.CodeUsage, "--file %s: not a readable regular file", f)
		}
		rel := path.Clean(filepath.ToSlash(f))
		if filepath.IsAbs(f) || rel == ".." || strings.HasPrefix(rel, "../") || strings.HasPrefix(rel, "/") {
			rel = filepath.Base(f)
		}
		if seen[rel] {
			return fail(wire.CodeUsage, "--file: two fixtures are named %s", rel)
		}
		seen[rel] = true
		extras = append(extras, client.Extra{Name: "files/" + rel, Abs: abs})
	}

	args := []string{"--rounds", strconv.Itoa(a.rounds), "--warmup", strconv.Itoa(a.warmup),
		"--copies", strconv.Itoa(max(a.copies, 1)), "--runs", strconv.Itoa(max(a.runs, 1)),
		"--seed", strconv.FormatUint(a.seed, 10), "--max-load", strconv.FormatFloat(a.maxLoad, 'g', -1, 64)}
	if a.pmuSudo {
		args = append(args, "--pmu-sudo")
		if a.pmuWrapper != "" && a.pmuWrapper != perfstat.DefaultPath {
			args = append(args, "--pmu-wrapper", a.pmuWrapper)
		}
	}
	if a.baseline != "" {
		args = append(args, "--baseline", a.baseline)
	}
	for _, p := range a.aa {
		args = append(args, "--aa", p)
	}
	if a.stdin != "" {
		abs := a.stdin
		if !filepath.IsAbs(abs) {
			abs = filepath.Join(a.dir, abs)
		}
		if st, err := os.Stat(abs); err != nil || !st.Mode().IsRegular() {
			return fail(wire.CodeUsage, "--stdin %s: not a readable regular file", a.stdin)
		}
		extras = append(extras, client.Extra{Name: "stdin", Abs: abs})
		args = append(args, "--stdin", "stdin")
	}
	args = append(args, driver...)

	// The root wrapper and its sudo rule are set up host by host.
	if a.pmuSudo && pooled(o, d.Getenv) {
		return fail(wire.CodeUsage, "--pmu-sudo needs the host that has its sudo rule: name it with --host")
	}
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	tr, err := d.target(ctx, o, cmd.ErrOrStderr(), 1, a.dir, true)
	if err != nil {
		return err
	}
	prog, err := driverProgram(d, tr)
	if err != nil {
		return err
	}
	script, cleanup, err := writeLauncher(prog)
	if err != nil {
		return fail(wire.CodeUsage, "%v", err)
	}
	defer cleanup()

	req := client.Request{
		Op: "exec", Go: o.Go, Cores: 1, WaitSec: int(o.Wait.Seconds()), MaxLoad: o.MaxLoad,
		MaxOutput: o.MaxOutputMB << 20, Env: o.Env, NoTree: true, Args: args,
		Binary: &client.Extra{Name: "startbench.sh", Abs: script}, Extras: extras,
		Stdout: cmd.OutOrStdout(), Stderr: cmd.ErrOrStderr(), Verbose: o.Verbose,
	}
	return runRequest(cmd, tr, o, req)
}

func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

// driverProgram is the shell word naming the program that runs the host half:
// the installed agent of this very version, or Deps.DriverPath.
func driverProgram(d Deps, tr client.Transport) (string, error) {
	if d.DriverPath != "" {
		if !safeProg.MatchString(d.DriverPath) {
			return "", fail(wire.CodeUsage, "driver path %q has characters a launcher cannot carry", d.DriverPath)
		}
		return d.DriverPath, nil
	}
	s, ok := tr.(*client.SSH)
	if !ok || !safeProg.MatchString(s.Agent) {
		return "", fail(wire.CodeUsage, "startbench needs the ssh transport")
	}
	return "$HOME/.cache/offload/bin/" + s.Agent + "/offload", nil
}

// writeLauncher writes the shell script shipped as the exec binary: it hands
// the arguments to the host's offload (the driver), pointing it at the
// directory the files were placed in.
func writeLauncher(prog string) (string, func(), error) {
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", nil, err
	}
	dir := filepath.Join(cache, "offload")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", nil, err
	}
	f, err := launcherTemp(dir, "startbench-*.sh")
	if err != nil {
		return "", nil, err
	}
	name := f.Name()
	_, werr := fmt.Fprintf(launcherOut(f), "#!/bin/sh\nexec \"%s\" startbench-run --bin-dir \"$(dirname \"$0\")\" \"$@\"\n", prog)
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		os.Remove(name)
		return "", nil, werr
	}
	if err := os.Chmod(name, 0o700); err != nil { // runnable, as a launcher must be
		os.Remove(name)
		return "", nil, err
	}
	return name, func() { os.Remove(name) }, nil
}

// launcherTemp is a variable so that a test can make the creation fail
// whoever runs it (a read-only directory does not stop root).
var launcherTemp = os.CreateTemp

// launcherOut is a variable so that a test can make the write fail.
var launcherOut = func(f *os.File) io.Writer { return f }
