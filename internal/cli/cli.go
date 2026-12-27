// Package cli is the offload command line.
package cli

import (
	"context"
	"debug/elf"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"github.com/go-fleettools/offload/internal/agent"
	"github.com/go-fleettools/offload/internal/client"
	"github.com/go-fleettools/offload/internal/tree"
	"github.com/go-fleettools/offload/internal/wire"
	"github.com/go-hamadryad/hamadryad/cobra"
)

// DefaultGo is the toolchain used on the host. The host's system Go is never
// used: it is older than the fleet's.
const DefaultGo = "1.27.5"

// ExitError carries the process exit status.
type ExitError struct {
	Code int
	Msg  string
}

func (e *ExitError) Error() string { return e.Msg }

// Deps are the seams tests replace.
type Deps struct {
	Transport func(o *Options) (client.Transport, error) // nil = ssh
	Getwd     func() (string, error)
	Getenv    func(string) string
	Version   string
	Reserve   int                    // agent: physical cores never taken
	ConfigDir func() (string, error) // nil = os.UserConfigDir (the hosts file and the --delegate allow-list)
	// DriverPath, when set, is the program the startbench launcher runs on the
	// host in place of the installed agent (tests).
	DriverPath string
}

// Options are offload's own flags, parsed from the front of the arguments.
type Options struct {
	Host        string
	Cores       int
	Wait        time.Duration
	MaxLoad     float64
	MaxOutputMB int64
	MinFreeGB   float64 // the host's free disk floor; 0 switches the check off
	Avoid       []int
	Go          string
	Env         map[string]string
	AgentBinary string
	Delegate    string          // test only: an allow-listed program run locally in place of the host
	Set         map[string]bool // the flags given on the command line
	WithGit     bool
	Verbose     bool
	Help        bool
}

// RootCmd builds the command with the real dependencies.
func RootCmd() *cobra.Command {
	return NewRoot(Deps{Getwd: os.Getwd, Getenv: os.Getenv, Version: buildVersion(), Reserve: 4})
}

func buildVersion() string {
	bi, ok := debug.ReadBuildInfo()
	return versionOf(bi, ok)
}

// versionOf is the module version recorded in bi, or "(devel)".
func versionOf(bi *debug.BuildInfo, ok bool) string {
	if ok && bi.Main.Version != "" {
		return bi.Main.Version
	}
	return "(devel)"
}

const flagHelp = `Flags of offload itself go BEFORE the go arguments:
  --host NAME           ssh host (default $OFFLOAD_HOST; else a host picked from the pool: the
                        offload-ccdps VMs, or the lines of <user config dir>/offload/hosts. Among those with
                        idle cores, load under --max-load and disk over --min-free-gb, one of the least
                        loaded, the same one for the same module. status and setup act on every host)
  --cores N             physical cores for the run (default 4; bench 1; exec 1)
  --wait DURATION       how long to queue for idle cores (default 2m)
  --max-load X          refuse when the host's 1-minute load is above X (default 28)
  --max-output-mb N     stop the run after N MiB of output (default 64)
  --min-free-gb X       refuse when the host has less than X GiB free for its cache (default 5; 0 = no check)
  --avoid LIST          physical cores never to use, e.g. 9,13
  --go VERSION          toolchain on the host (default ` + DefaultGo + `)
  --env NAME=VALUE      forward a variable (repeatable; secret-looking names are refused)
  --pass NAME           forward NAME from the local environment (repeatable)
  --with-git            also ship a minimal .git (the real index, an unborn HEAD, no object and no
                        config), so a test may ask git which files the checkout TRACKS. No history
                        travels: on the host git rev-parse HEAD fails and git status reads every
                        tracked file as added
  --agent-binary PATH   install this linux/amd64 offload as the agent (development)
  --delegate PATH       (test only) run PATH, an absolute path listed in <user config dir>/offload/delegates,
                        on THIS machine instead of go test on the host, for code the host cannot run
                        (another GOOS/GOARCH, an emulator); the arguments after the flags are its own.
                        Its status 0 passes, 1 fails, any other is no verdict: 81
  -v, --verbose         report the cores, queueing and run time
Exit status: go's own, or 64 usage, 71 host unreachable, 72 host over its load
threshold or without idle cores, 73 all slots taken (or other admissions held
the admission lock until the end of --wait), 74 request refused, 75
protocol error, 76 output limit, 77 agent install failed, 80 host disk below --min-free-gb. Never a local fallback.`

// NewRoot builds the command tree.
func NewRoot(d Deps) *cobra.Command {
	if d.Getwd == nil {
		d.Getwd = os.Getwd
	}
	if d.Getenv == nil {
		d.Getenv = os.Getenv
	}
	root := &cobra.Command{
		Use:           "offload",
		Short:         "Run go test, fuzz, bench and build on a shared remote host, pinned to idle cores",
		SilenceUsage:  true,
		SilenceErrors: true,
		Args:          cobra.NoArgs,
		RunE:          func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	for _, op := range []struct{ name, short, usage string }{
		{"test", "go test on the host", "offload test [flags of offload] [go test flags] ./pkg/..."},
		{"fuzz", "go test -fuzz on the host; new corpus files come back", "offload fuzz [flags of offload] -fuzz FuzzX [-fuzztime 30s] ./pkg"},
		{"bench", "benchmarks on one exclusive core of the host", "offload bench [flags of offload] [go test flags] ./pkg"},
		{"build", "go build on the host (-o brings the binaries back)", "offload build [flags of offload] [-o out] [go build flags] ./cmd/x"},
		{"exec", "run a linux/amd64 binary on the host (for go test -exec)", `offload exec [flags of offload] BINARY [args]   (go test -exec "offload exec")`},
	} {
		op := op
		root.AddCommand(&cobra.Command{
			Use:                op.name,
			Short:              op.short,
			Long:               op.short + "\n\nUsage: " + op.usage + "\n\n" + flagHelp,
			DisableFlagParsing: true,
			SilenceUsage:       true,
			SilenceErrors:      true,
			RunE: func(cmd *cobra.Command, args []string) error {
				return runOp(cmd, d, op.name, args)
			},
		})
	}
	root.AddCommand(&cobra.Command{
		Use:                "status",
		Short:              "Show load, free disk and held cores of the host, or of every host of the pool",
		DisableFlagParsing: true,
		SilenceUsage:       true,
		SilenceErrors:      true,
		RunE:               func(cmd *cobra.Command, args []string) error { return runOp(cmd, d, "status", args) },
	})
	root.AddCommand(&cobra.Command{
		Use:                "setup",
		Short:              "Install the agent on the host, or on every host of the pool",
		DisableFlagParsing: true,
		SilenceUsage:       true,
		SilenceErrors:      true,
		RunE:               func(cmd *cobra.Command, args []string) error { return runSetup(cmd, d, args) },
	})
	addStartbench(root, d)
	addHook(root)
	root.AddCommand(&cobra.Command{
		Use:   "version",
		Short: "Print the version",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			fmt.Fprintln(cmd.OutOrStdout(), "offload", d.Version)
			return nil
		},
	})
	root.AddCommand(&cobra.Command{
		Use:    "agent",
		Short:  "The remote half; speaks the framed protocol on stdin/stdout (not for humans)",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			home, err := os.UserHomeDir()
			if err != nil {
				return err
			}
			cfg := agent.Config{
				Base: filepath.Join(home, ".cache", "offload"), Home: home,
				Pin: agent.TasksetPin, Build: d.Version, Reserve: d.Reserve,
			}
			agent.FixUmask()
			return agent.Serve(cmd.Context(), cmd.InOrStdin(), cmd.OutOrStdout(), cfg)
		},
	})
	return root
}

// ParseOptions splits the arguments into offload's own flags (only at the
// front) and the rest, which belongs to go or to the program. A flag that is
// not offload's starts the rest, so go flags need no "--".
func ParseOptions(args []string, getenv func(string) string) (*Options, []string, error) {
	o := &Options{
		Cores: 0, Wait: 2 * time.Minute, MaxLoad: 28, MaxOutputMB: 64,
		MinFreeGB: float64(agent.DefaultMinFree) / (1 << 30),
		Go:        DefaultGo, Env: map[string]string{}, Set: map[string]bool{},
	}
	if h := getenv("OFFLOAD_HOST"); h != "" {
		o.Host = h
	}
	valued := map[string]bool{"host": true, "cores": true, "wait": true, "max-load": true, "max-output-mb": true,
		"min-free-gb": true, "avoid": true, "go": true, "env": true, "pass": true, "agent-binary": true,
		"delegate": true}
	i := 0
	for i < len(args) {
		a := args[i]
		if a == "--" {
			i++
			break
		}
		if a == "-h" || a == "--help" {
			o.Help = true
			i++
			continue
		}
		if a == "-v" || a == "--verbose" {
			o.Verbose = true
			i++
			continue
		}
		if a == "--with-git" {
			o.WithGit = true
			o.Set["with-git"] = true
			i++
			continue
		}
		if !strings.HasPrefix(a, "--") {
			break
		}
		name, val, hasVal := strings.Cut(a[2:], "=")
		if !valued[name] {
			break
		}
		if !hasVal {
			if i+1 >= len(args) {
				return nil, nil, fmt.Errorf("--%s needs a value", name)
			}
			i++
			val = args[i]
		}
		i++
		o.Set[name] = true
		var err error
		switch name {
		case "host":
			o.Host = val
		case "cores":
			o.Cores, err = strconv.Atoi(val)
			if err == nil && (o.Cores < 1 || o.Cores > 64) {
				err = errors.New("must be 1..64")
			}
		case "wait":
			o.Wait, err = time.ParseDuration(val)
			if err == nil && (o.Wait < 0 || o.Wait > 24*time.Hour) {
				err = errors.New("must be within 0..24h")
			}
		case "max-load":
			o.MaxLoad, err = strconv.ParseFloat(val, 64)
			// NaN compares false with everything, so it would disable the guard.
			if err == nil && (math.IsNaN(o.MaxLoad) || math.IsInf(o.MaxLoad, 0) || o.MaxLoad <= 0) {
				err = errors.New("must be a positive number")
			}
		case "max-output-mb":
			o.MaxOutputMB, err = strconv.ParseInt(val, 10, 64)
			if err == nil && (o.MaxOutputMB < 1 || o.MaxOutputMB > 4096) {
				err = errors.New("must be 1..4096")
			}
		case "min-free-gb":
			o.MinFreeGB, err = strconv.ParseFloat(val, 64)
			// NaN compares false with everything, so it would disable the guard.
			if err == nil && (math.IsNaN(o.MinFreeGB) || o.MinFreeGB < 0 || o.MinFreeGB > 1<<20) {
				err = errors.New("must be 0..1048576 (0 switches the check off)")
			}
		case "avoid":
			for _, s := range strings.Split(val, ",") {
				n, e := strconv.Atoi(strings.TrimSpace(s))
				if e != nil || n < 0 || n > 255 {
					err = fmt.Errorf("bad core %q", s)
					break
				}
				o.Avoid = append(o.Avoid, n)
			}
		case "go":
			o.Go = val
		case "agent-binary":
			o.AgentBinary = val
		case "delegate":
			o.Delegate = val
		case "env":
			k, v, ok := strings.Cut(val, "=")
			if !ok {
				err = errors.New("want NAME=VALUE")
				break
			}
			err = wire.CheckEnv(k, v)
			o.Env[k] = v
		case "pass":
			v, ok := lookup(getenv, val)
			if !ok {
				err = fmt.Errorf("%s is not set locally", val)
				break
			}
			err = wire.CheckEnv(val, v)
			o.Env[val] = v
		}
		if err != nil {
			return nil, nil, fmt.Errorf("--%s: %w", name, err)
		}
	}
	return o, args[i:], nil
}

func lookup(getenv func(string) string, k string) (string, bool) {
	v := getenv(k)
	return v, v != ""
}

func fail(code int, format string, a ...any) error {
	return &ExitError{Code: code, Msg: fmt.Sprintf(format, a...)}
}

var versionOK = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+([-+][A-Za-z0-9.+-]*)?$`)

func (d Deps) transport(o *Options, stderr io.Writer) (client.Transport, error) {
	if d.Transport != nil {
		return d.Transport(o)
	}
	name := d.Version
	if o.AgentBinary != "" {
		n, err := client.DevAgentName(o.AgentBinary)
		if err != nil {
			return nil, fail(wire.CodeUsage, "%v", err)
		}
		name = n
	} else if !versionOK.MatchString(name) || strings.Contains(name, "+dirty") {
		return nil, fail(wire.CodeUsage, "this is a development build (%s): pass --agent-binary, or install a tagged release", name)
	}
	return &client.SSH{Host: o.Host, Agent: name, Stderr: stderr}, nil
}

func runSetup(cmd *cobra.Command, d Deps, args []string) error {
	o, rest, err := ParseOptions(args, d.Getenv)
	if err != nil {
		return fail(wire.CodeUsage, "%v", err)
	}
	if o.Help {
		return cmd.Help()
	}
	if len(rest) != 0 {
		return fail(wire.CodeUsage, "setup takes only offload's own flags")
	}
	if pooled(o, d.Getenv) {
		return setupAll(cmd, d, o)
	}
	tr, err := d.transport(o, cmd.ErrOrStderr())
	if err != nil {
		return err
	}
	in, ok := tr.(installer)
	if !ok {
		return fail(wire.CodeUsage, "this transport needs no setup")
	}
	if err := in.Install(cmd.Context(), o.Go, o.AgentBinary); err != nil {
		return asExit(err)
	}
	fmt.Fprintln(cmd.OutOrStdout(), "offload: agent installed on", o.Host)
	return nil
}

type installer interface {
	Install(ctx context.Context, goVersion, binary string) error
}

func asExit(err error) error {
	var ce *client.Error
	if errors.As(err, &ce) {
		return &ExitError{Code: ce.Code, Msg: ce.Msg}
	}
	return &ExitError{Code: wire.CodeProtocol, Msg: err.Error()}
}

// minFreeBytes is the wire value of --min-free-gb: bytes, or -1 for 0 (no
// check), because on the wire 0 means "the agent's default".
func minFreeBytes(gb float64) int64 {
	if gb == 0 {
		return -1
	}
	// Round up: a tiny positive floor must not truncate to 0, which the wire
	// reads as "the agent's default" (the strictest floor of all).
	return int64(math.Ceil(gb * (1 << 30)))
}

func runOp(cmd *cobra.Command, d Deps, op string, args []string) error {
	o, rest, err := ParseOptions(args, d.Getenv)
	if err != nil {
		return fail(wire.CodeUsage, "%v", err)
	}
	if o.Help {
		return cmd.Help()
	}
	// Both of these would otherwise be dropped without a word: a delegate runs
	// in this very checkout, where .git is already there, and status ships no
	// tree at all.
	if o.WithGit && o.Delegate != "" {
		return fail(wire.CodeUsage, "--with-git is pointless with --delegate: the delegate runs in this checkout, which has its .git")
	}
	if o.WithGit && op == "status" {
		return fail(wire.CodeUsage, "--with-git is for a run that ships the tree; status ships none")
	}
	if o.Delegate != "" {
		if op != "test" {
			return fail(wire.CodeUsage, "--delegate is for offload test only")
		}
		// These flags shape a run on the host; a delegate runs here, so they
		// would be dropped without a word.
		for _, name := range []string{"host", "cores", "wait", "max-load", "max-output-mb", "min-free-gb",
			"avoid", "go", "env", "pass", "agent-binary"} {
			if o.Set[name] {
				return fail(wire.CodeUsage, "--delegate is incompatible with --%s (it shapes a run on the host; give the delegate its own flags after its path)", name)
			}
		}
		return runDelegate(cmd, d, o.Delegate, rest)
	}
	req := client.Request{
		Op: op, Env: o.Env, Go: o.Go, Cores: o.Cores, WaitSec: int(o.Wait.Seconds()),
		MaxLoad: o.MaxLoad, MaxOutput: o.MaxOutputMB << 20, Avoid: o.Avoid, MinFree: minFreeBytes(o.MinFreeGB),
		Stdout: cmd.OutOrStdout(), Stderr: cmd.ErrOrStderr(), Verbose: o.Verbose,
		WithGit: o.WithGit,
	}
	if req.Dir, err = d.Getwd(); err != nil {
		return fail(wire.CodeUsage, "%v", err)
	}
	if req.Cores == 0 {
		switch op {
		case "bench", "exec", "status":
			req.Cores = 1
		default:
			req.Cores = 4
		}
	}
	req.Args = rest
	switch op {
	case "fuzz":
		if !hasFlag(rest, "fuzz") {
			return fail(wire.CodeUsage, "offload fuzz needs -fuzz FuzzName (go test -fuzz)")
		}
	case "build":
		req.Args, req.BuildOut, err = splitOutput(rest)
		if err != nil {
			return fail(wire.CodeUsage, "%v", err)
		}
	case "exec":
		if len(rest) == 0 {
			return fail(wire.CodeUsage, "offload exec needs the binary to run")
		}
		bin := rest[0]
		if !filepath.IsAbs(bin) {
			bin = filepath.Join(req.Dir, bin)
		}
		if err := checkLinuxAMD64(bin); err != nil {
			return fail(wire.CodeUsage, "%v (build it with GOOS=linux GOARCH=amd64)", err)
		}
		req.Binary = &client.Extra{Name: safeName(filepath.Base(bin)), Abs: bin}
		req.Args = rest[1:]
	case "status":
		if len(rest) != 0 {
			return fail(wire.CodeUsage, "status takes only offload's own flags")
		}
	}
	if op == "status" {
		if pooled(o, d.Getenv) {
			return statusAll(cmd, d, o, req)
		}
	} else if pooled(o, d.Getenv) {
		// Refuse what needs no host before probing any.
		if _, err := tree.FindModuleRoot(req.Dir); err != nil {
			return fail(wire.CodeUsage, "%v", err)
		}
	}
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	// Which host ran a benchmark is part of its result.
	tr, err := d.target(ctx, o, cmd.ErrOrStderr(), req.Cores, req.Dir, op == "bench")
	if err != nil {
		return err
	}
	return runRequest(cmd, tr, o, req)
}

// runRequest sends req to the host, installing the agent once when it is
// missing, and turns the outcome into an error carrying the exit status.
func runRequest(cmd *cobra.Command, tr client.Transport, o *Options, req client.Request) error {
	return runLimited(cmd, tr, o, req, 0)
}

// runLimited is runRequest with each exchange with the host bounded by limit,
// when it is positive. The install is not: it can take minutes.
func runLimited(cmd *cobra.Command, tr client.Transport, o *Options, req client.Request, limit time.Duration) error {
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	exchange := func() (*client.Result, error) {
		if limit <= 0 {
			return client.Run(ctx, tr, req)
		}
		lctx, cancel := context.WithTimeout(ctx, limit)
		defer cancel()
		return client.Run(lctx, tr, req)
	}
	res, err := exchange()
	var te *client.TransportError
	if errors.As(err, &te) && errors.Is(te.Kind, client.ErrNotInstalled) {
		in, ok := tr.(installer)
		if !ok {
			return asExit(err)
		}
		fmt.Fprintln(cmd.ErrOrStderr(), "offload: installing the agent on", o.Host)
		if ierr := in.Install(ctx, o.Go, o.AgentBinary); ierr != nil {
			return asExit(ierr)
		}
		res, err = exchange()
	}
	if err != nil {
		return asExit(err)
	}
	if res.Code != 0 {
		return &ExitError{Code: res.Code}
	}
	return nil
}

// hasFlag reports whether args hold -name or --name, with or without =value,
// before a "--".
func hasFlag(args []string, name string) bool {
	for _, a := range args {
		if a == "--" {
			return false
		}
		a = strings.TrimLeft(a, "-")
		if a == name || strings.HasPrefix(a, name+"=") {
			return true
		}
	}
	return false
}

// splitOutput removes -o from go build's arguments; offload handles it, since
// the binary has to come back from the host.
func splitOutput(args []string) ([]string, string, error) {
	var rest []string
	var out string
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--":
			return append(rest, args[i:]...), out, nil
		case a == "-o" || a == "--o":
			if i+1 >= len(args) {
				return nil, "", errors.New("-o needs a value")
			}
			i++
			out = args[i]
		case strings.HasPrefix(a, "-o="):
			out = a[3:]
		case strings.HasPrefix(a, "--o="):
			out = a[4:]
		default:
			rest = append(rest, a)
		}
	}
	return rest, out, nil
}

var nameOK = regexp.MustCompile(`[^A-Za-z0-9._+-]`)

func safeName(s string) string {
	s = nameOK.ReplaceAllString(s, "_")
	if s == "" || s == "." || s == ".." {
		return "bin"
	}
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}

// checkLinuxAMD64 refuses a binary the host cannot run.
func checkLinuxAMD64(path string) error {
	f, err := elf.Open(path)
	if err != nil {
		return fmt.Errorf("%s is not an ELF executable: %w", path, err)
	}
	defer f.Close()
	if f.Machine != elf.EM_X86_64 || f.Class != elf.ELFCLASS64 || f.Data != elf.ELFDATA2LSB {
		return fmt.Errorf("%s is %s %s, the host runs linux/amd64", path, f.Class, f.Machine)
	}
	return nil
}
