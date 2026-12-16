// Package perfstat is the root-owned wrapper behind `startbench --pmu-sudo`.
//
// It is the ONLY program a sudoers rule names:
//
//	<user> ALL=(root) NOPASSWD: /usr/local/libexec/offload-perfstat
//
// Its argument list is the measured program and its arguments, after "--",
// and nothing else: the perf path, the events, the output channel and the
// privilege drop are fixed here, so the rule is not a root shell the way a
// rule for perf itself is (perf runs any command and writes any file).
//
//	offload-perfstat -- PROG ARGS...
//	  sudo -n offload-perfstat           (stage 1, root, from sudo)
//	    /usr/bin/perf stat -x, -e EVENTS --log-fd 3 --
//	      offload-perfstat --drop -- PROG ARGS...   (stage 2, root, from perf)
//	        /usr/bin/setpriv --reuid U --regid G --init-groups
//	            --inh-caps=-all --bounding-set=-all --no-new-privs --
//	          /usr/bin/env -i GOMAXPROCS=1 PATH=... PROG ARGS...
//
// Counters travel from perf to stage 1 over a pipe (perf --log-fd) and out on
// stage 1's standard output. perf does not mark that descriptor close-on-exec,
// so stage 2 closes every descriptor above 2 before anything is exec'd: the
// measured program inherits no descriptor of root's.
package perfstat

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
)

// Events are the counters read per label (perf-stat(1) -e): a fixed list, never
// taken from the caller.
var Events = []string{"cycles:u", "cycles:k", "page-faults", "instructions:u"}

// Marker is the first line stage 1 writes to its standard output. It proves the
// wrapper itself ran (sudo did not refuse), so a refusal is never read from the
// measured program's standard error.
const Marker = "# offload-perfstat v1"

// DefaultPath is where the wrapper is installed, root-owned 0755.
const DefaultPath = "/usr/local/libexec/offload-perfstat"

// ChildPath is the whole PATH of the measured program.
const ChildPath = "/usr/local/bin:/usr/bin:/bin"

// maxCounters bounds what stage 1 forwards from perf.
const maxCounters = 64 << 10

// Paths are the programs the wrapper runs, all absolute.
type Paths struct{ Perf, Setpriv, Env, Self string }

// Default are the fixed paths; Self is filled in from os.Executable.
var Default = Paths{Perf: "/usr/bin/perf", Setpriv: "/usr/bin/setpriv", Env: "/usr/bin/env"}

// ParseArgs reads the wrapper's arguments (without the program name): either
// "-- PROG ARGS..." or "--drop -- PROG ARGS...". Anything else is refused, and
// so is an empty program or a program name holding "=": env(1) reads
// "NAME=VALUE" in command position as an assignment (even right after "--") and
// would run the next word instead.
func ParseArgs(args []string) (drop bool, prog []string, err error) {
	if len(args) > 0 && args[0] == "--drop" {
		drop, args = true, args[1:]
	}
	if len(args) < 2 || args[0] != "--" {
		return false, nil, errors.New("usage: offload-perfstat -- PROGRAM [ARGUMENT...]")
	}
	prog = args[1:]
	if prog[0] == "" {
		return false, nil, errors.New("empty program name")
	}
	if strings.Contains(prog[0], "=") {
		return false, nil, fmt.Errorf("program name %q holds \"=\": env(1) would read it as an assignment; give a path such as ./name", prog[0])
	}
	return drop, prog, nil
}

// ParseIDs reads the invoking user from SUDO_UID and SUDO_GID: both must be
// plain decimal numbers, and neither may be 0 (the program must not stay root).
func ParseIDs(getenv func(string) string) (uid, gid int, err error) {
	uid, err = parseID(getenv, "SUDO_UID")
	if err != nil {
		return 0, 0, err
	}
	gid, err = parseID(getenv, "SUDO_GID")
	if err != nil {
		return 0, 0, err
	}
	return uid, gid, nil
}

func parseID(getenv func(string) string, name string) (int, error) {
	s := getenv(name)
	if s == "" {
		return 0, fmt.Errorf("%s is not set: run it through sudo", name)
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0, fmt.Errorf("%s=%q is not a number", name, s)
		}
	}
	n, err := strconv.ParseUint(s, 10, 31)
	if err != nil {
		return 0, fmt.Errorf("%s=%q is not a valid id", name, s)
	}
	if n == 0 {
		return 0, fmt.Errorf("%s is 0: the measured program would stay root", name)
	}
	return int(n), nil
}

// perfArgv is perf's command line: stage 2 is the measured command.
func perfArgv(p Paths, prog []string) []string {
	a := []string{p.Perf, "stat", "-x,", "-e", strings.Join(Events, ","), "--log-fd", "3", "--", p.Self, "--drop", "--"}
	return append(a, prog...)
}

// dropArgv is setpriv's command line, ending in env -i and the program.
func dropArgv(p Paths, uid, gid int, prog []string) []string {
	a := []string{p.Setpriv,
		"--reuid=" + strconv.Itoa(uid), "--regid=" + strconv.Itoa(gid), "--init-groups",
		"--inh-caps=-all", "--bounding-set=-all", "--no-new-privs", "--",
		p.Env, "-i", "GOMAXPROCS=1", "PATH=" + ChildPath}
	// no "--" here: after an assignment env(1) takes the next word as the
	// command ("env -i A=1 -- x" tries to run "--", measured on the host), and
	// ParseArgs has refused a prog[0] that env could read as an assignment
	return append(a, prog...)
}

// osPipe is a seam so a test can force the pipe failure.
var osPipe = os.Pipe

// Run is stage 1. euid is the process's effective uid; getenv reads the
// environment sudo built. It returns the exit status.
func Run(p Paths, args []string, getenv func(string) string, euid int, stdout, stderr io.Writer) int {
	if euid != 0 {
		fmt.Fprintln(stderr, "offload-perfstat: must run as root, through sudo")
		return 2
	}
	drop, prog, err := ParseArgs(args)
	if err != nil || drop {
		if err == nil {
			err = errors.New("--drop is internal to the wrapper")
		}
		fmt.Fprintln(stderr, "offload-perfstat:", err)
		return 2
	}
	uid, gid, err := ParseIDs(getenv)
	if err != nil {
		fmt.Fprintln(stderr, "offload-perfstat:", err)
		return 2
	}
	r, w, err := osPipe()
	if err != nil {
		fmt.Fprintln(stderr, "offload-perfstat:", err)
		return 2
	}
	defer r.Close()
	fmt.Fprintln(stdout, Marker)
	argv := perfArgv(p, prog)
	cmd := exec.Command(argv[0], argv[1:]...)
	// SUDO_UID and SUDO_GID reach stage 2 through perf; nothing else does.
	cmd.Env = []string{"PATH=" + ChildPath, "SUDO_UID=" + strconv.Itoa(uid), "SUDO_GID=" + strconv.Itoa(gid)}
	cmd.ExtraFiles = []*os.File{w}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		w.Close()
		fmt.Fprintln(stderr, "offload-perfstat:", err)
		return 2
	}
	w.Close() // only perf holds the write end now
	_, _ = io.Copy(stdout, io.LimitReader(r, maxCounters))
	_, _ = io.Copy(io.Discard, r) // never leave perf blocked on a full pipe
	if err := cmd.Wait(); err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return ee.ExitCode()
		}
		fmt.Fprintln(stderr, "offload-perfstat:", err)
		return 2
	}
	return 0
}

// Drop is stage 2: it never returns when it succeeds. It closes every
// descriptor above 2, then execs setpriv with an empty environment.
func Drop(p Paths, args []string, getenv func(string) string, euid int, stderr io.Writer) int {
	if euid != 0 {
		fmt.Fprintln(stderr, "offload-perfstat: must run as root, through sudo")
		return 2
	}
	drop, prog, err := ParseArgs(args)
	if err != nil || !drop {
		if err == nil {
			err = errors.New("not the internal stage")
		}
		fmt.Fprintln(stderr, "offload-perfstat:", err)
		return 2
	}
	uid, gid, err := ParseIDs(getenv)
	if err != nil {
		fmt.Fprintln(stderr, "offload-perfstat:", err)
		return 2
	}
	closeFrom3()
	argv := dropArgv(p, uid, gid, prog)
	err = syscall.Exec(argv[0], argv, []string{})
	fmt.Fprintln(stderr, "offload-perfstat:", err)
	return 2
}
