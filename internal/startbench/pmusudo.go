package startbench

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"

	"github.com/go-fleettools/offload/internal/perfstat"
)

// childPath is the PATH of the command that runs sudo: sudo resets the
// environment anyway, so nothing of the caller's is passed on.
const childPath = "/usr/bin:/bin"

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

// wrapperPath is the root wrapper: always absolute (sudoers matches the
// absolute path), the default when none is given.
func (c *Config) wrapperPath() (string, error) {
	w := c.Wrapper
	if w == "" {
		w = perfstat.DefaultPath
	}
	if !path.IsAbs(w) { // a POSIX path on the remote host, whatever the local OS
		return "", fmt.Errorf("%w: --pmu-wrapper %q must be an absolute path (sudoers matches the absolute path)", ErrPMU, w)
	}
	return w, nil
}

// sudoArgv is the whole command of one round under --pmu-sudo:
//
//	sudo -n WRAPPER -- PROG ARGS
//
// The wrapper, the only program sudoers lets through, owns the events, perf's
// path and the drop to the invoking user; nothing but the program is chosen here.
func sudoArgv(sudo, wrapper string, argv []string) []string {
	return append([]string{sudo, "-n", wrapper, "--"}, argv...)
}

// capBuf keeps at most max bytes and drops the rest.
type capBuf struct {
	b   bytes.Buffer
	max int
}

func (c *capBuf) Write(p []byte) (int, error) {
	if room := c.max - c.b.Len(); room > 0 {
		c.b.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}

// perfSudo is perfOnce under --pmu-sudo: the counters come back on the
// wrapper's standard output, after its marker line. The marker, not a match on
// stderr, tells a sudo refusal (the wrapper never ran) from a run: the measured
// program's own standard error cannot fake either.
func (c *Config) perfSudo(s Spec) (map[string]float64, error) {
	sudo, err := tool(c.Sudo, "sudo")
	if err != nil {
		return nil, err
	}
	wrapper, err := c.wrapperPath()
	if err != nil {
		return nil, err
	}
	cmd, done, err := c.command(Spec{Label: s.Label, Argv: sudoArgv(sudo, wrapper, s.Argv)})
	if err != nil {
		return nil, err
	}
	defer done()
	cmd.Env = []string{"PATH=" + childPath} // the caller's environment is not passed on
	out := &capBuf{max: 1 << 20}
	var tail tailBuf
	cmd.Stdout = out
	cmd.Stderr = &tail
	runErr := cmd.Run()
	said := func(err error) error {
		if t := tail.String(); t != "" {
			return fmt.Errorf("%w; perf said: %s", err, t)
		}
		return err
	}
	body, ok := strings.CutPrefix(out.b.String(), perfstat.Marker+"\n")
	if !ok {
		return nil, said(fmt.Errorf("%w: sudo -n %s did not run (refused, or not installed as the root wrapper): %v", ErrPMU, wrapper, runErr))
	}
	got, err := ParsePerf(strings.NewReader(body))
	if err != nil {
		if runErr != nil && errors.Is(err, ErrPMU) {
			return nil, said(fmt.Errorf("%w: perf stat failed: %v", ErrPMU, runErr))
		}
		return nil, said(err)
	}
	return got, nil
}

// PMUVia describes, for the report, how the counters were read.
func (c *Config) pmuVia() string {
	if !c.PMUSudo {
		return ""
	}
	return fmt.Sprintf("counters read by the root wrapper offload-perfstat under `sudo -n`; the measured program ran as uid=%d gid=%d, no-new-privs, "+
		"environment GOMAXPROCS and PATH only. The wrapper chain is counted in every label alike: absolute counts include it, only the differences between labels are meaningful.",
		os.Getuid(), os.Getgid())
}
