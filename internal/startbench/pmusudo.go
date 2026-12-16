package startbench

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// childPath is the PATH of a measured command run through --pmu-sudo: sudo
// resets the environment, so the child's is rebuilt here and never copied from
// the caller's (which can hold tokens).
const childPath = "/usr/local/bin:/usr/bin:/bin"

// SudoChildEnv is the whole environment of a measured command under
// --pmu-sudo (env -i, then these): GOMAXPROCS=1 as without sudo, a fixed PATH,
// and HOME only when it is an absolute path. Nothing else of the caller's.
func SudoChildEnv(home string) []string {
	env := []string{"GOMAXPROCS=1", "PATH=" + childPath}
	if filepath.IsAbs(home) && !strings.ContainsAny(home, "\n\x00") {
		env = append(env, "HOME="+home)
	}
	return env
}

// absPath is a seam for tests: the path absolutiser.
var absPath = filepath.Abs

// tool resolves an absolute path: the override when given, else PATH.
func tool(override, name string) (string, error) {
	p := override
	if p == "" {
		var err error
		if p, err = exec.LookPath(name); err != nil {
			return "", fmt.Errorf("%w: --pmu-sudo needs %s, which is not installed", ErrPMU, name)
		}
	}
	abs, err := absPath(p)
	if err != nil {
		return "", fmt.Errorf("%w: %s: %v", ErrPMU, name, err)
	}
	return abs, nil
}

// pmuTools are the absolute paths --pmu-sudo runs: sudo, setpriv and env.
type pmuTools struct{ sudo, setpriv, env string }

// refuseRoot refuses uid 0: setpriv would hand the measured program to root.
func refuseRoot(uid int) error {
	if uid == 0 {
		return fmt.Errorf("%w: --pmu-sudo as root would leave the measured program root; run as the unprivileged user", ErrPMU)
	}
	return nil
}

func (c *Config) sudoTools(uid int) (pmuTools, error) {
	var t pmuTools
	err := refuseRoot(uid)
	if err != nil {
		return t, err
	}
	if t.sudo, err = tool(c.Sudo, "sudo"); err != nil {
		return t, err
	}
	if t.setpriv, err = tool(c.Setpriv, "setpriv"); err != nil {
		return t, err
	}
	t.env, err = tool(c.EnvProg, "env")
	return t, err
}

// sudoArgv is the whole command of one perf round under --pmu-sudo:
//
//	sudo -n PERF stat -x, -e EVENTS -o OUT -- SETPRIV --reuid=U --regid=G
//	    --init-groups -- ENV -i GOMAXPROCS=1 PATH=... PROG ARGS
//
// perf (and so sudo's one narrow rule) is the only privileged program; the
// measured program is dropped to the invoking user by setpriv(1).
func (c *Config) sudoArgv(t pmuTools, perf, out string, argv []string) []string {
	if abs, err := filepath.Abs(perf); err == nil {
		perf = abs // sudoers matches the absolute path
	}
	a := []string{t.sudo, "-n", perf, "stat", "-x,", "-e", strings.Join(PerfEvents, ","), "-o", out, "--",
		t.setpriv, fmt.Sprintf("--reuid=%d", os.Getuid()), fmt.Sprintf("--regid=%d", os.Getgid()), "--init-groups", "--",
		t.env, "-i"}
	a = append(a, SudoChildEnv(os.Getenv("HOME"))...)
	return append(a, argv...)
}

// readable is the permission error of opening path, if any: root's perf may
// recreate its output file root-owned 0600, which the user then cannot read.
func readable(path string) error {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			return err
		}
		return nil // any other failure is the caller's to report as before
	}
	return f.Close()
}

// PMUVia describes, for the report, how the counters were read.
func (c *Config) pmuVia() string {
	if !c.PMUSudo {
		return ""
	}
	return fmt.Sprintf("counters read by `sudo -n perf stat`; the measured program ran as uid=%d gid=%d under setpriv + env -i (environment: GOMAXPROCS, PATH, HOME only). "+
		"The wrapper chain is counted in every label alike: absolute counts include it, only the differences between labels are meaningful.",
		os.Getuid(), os.Getgid())
}
