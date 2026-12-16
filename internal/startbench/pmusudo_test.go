package startbench

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
)

const fakePerfBody = `out=; while [ "$1" != -- ]; do if [ "$1" = -o ]; then out=$2; fi; shift; done; shift
printf '1000,,cycles:u,1,100.00,,\n2000,,cycles:k,1,100.00,,\n7,,page-faults,1,100.00,,\n900,,instructions:u,1,100.00,,\n' > "$out"
%s
exec "$@"
`

// sudoRig is a rig whose sudo and setpriv are fakes that record their
// arguments: sudo -n drops its flag and resets the environment, setpriv skips
// its options up to "--" (it cannot change the uid of a test).
func sudoRig(t *testing.T, perfExtra string) *rig {
	r := newRig(t)
	a := r.script("a", "env > envdump\n")
	b := r.script("b", "env > envdump\n# differs\n")
	r.specs("a", a, "b", b, "a2", a)
	r.cfg.PMUSudo = true
	r.cfg.Perf = r.script("perf-fake", fmt.Sprintf(fakePerfBody, perfExtra))
	r.cfg.Sudo = r.script("sudo-fake", `printf '%s\n' "$@" > `+r.path("sudo.args")+`
[ "$1" = -n ] || exit 2
shift
exec /usr/bin/env -i PATH=/usr/bin:/bin "$@"
`)
	r.cfg.Setpriv = r.script("setpriv-fake", `printf '%s\n' "$@" > `+r.path("setpriv.args")+`
while [ "$1" != -- ]; do shift; done; shift
exec "$@"
`)
	return r
}

func TestPMUSudoArgvEnvAndHeader(t *testing.T) {
	t.Setenv("SECRET_TOKEN", "hunter2")
	t.Setenv("HOME", "/home/x")
	r := sudoRig(t, "")
	if code := runSafe(t, r.cfg); code != 0 {
		t.Fatalf("exit %d: %s", code, r.err.String())
	}
	argsB, err := os.ReadFile(r.path("sudo.args"))
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Split(strings.TrimSpace(string(argsB)), "\n")
	perf := r.cfg.Perf
	if len(args) < 9 || args[0] != "-n" || args[1] != perf || strings.Join(args[2:6], " ") != "stat -x, -e "+strings.Join(PerfEvents, ",") || args[6] != "-o" || args[8] != "--" {
		t.Fatalf("sudo argv %q", args)
	}
	tail := args[9:]
	wantTail := []string{r.cfg.Setpriv, fmt.Sprintf("--reuid=%d", os.Getuid()), fmt.Sprintf("--regid=%d", os.Getgid()), "--init-groups", "--",
		"env-placeholder", "-i", "GOMAXPROCS=1", "PATH=" + childPath, "HOME=/home/x"}
	if len(tail) != len(wantTail)+1 {
		t.Fatalf("tail %q", tail)
	}
	for i, w := range wantTail {
		if i == 5 { // the env program: an absolute path ending in env
			if !strings.HasPrefix(tail[i], "/") || !strings.HasSuffix(tail[i], "/env") {
				t.Errorf("env program %q", tail[i])
			}
			continue
		}
		if tail[i] != w {
			t.Errorf("tail[%d] = %q, want %q", i, tail[i], w)
		}
	}
	if !strings.HasPrefix(tail[len(tail)-1], "/") {
		t.Errorf("program %q is not absolute", tail[len(tail)-1])
	}
	if strings.Contains(string(argsB), "hunter2") || strings.Contains(string(argsB), "SECRET_TOKEN") {
		t.Errorf("the caller's environment is on the command line:\n%s", argsB)
	}
	dump, err := os.ReadFile(r.path("envdump"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(dump), "GOMAXPROCS=1") || strings.Contains(string(dump), "SECRET_TOKEN") || strings.Contains(string(dump), "hunter2") {
		t.Errorf("child environment:\n%s", dump)
	}
	out := r.out.String()
	for _, w := range []string{"PMU: counters read by `sudo -n perf stat`", fmt.Sprintf("uid=%d gid=%d", os.Getuid(), os.Getgid()), "only the differences between labels are meaningful", "| a | 1000 | 2000 | 7 | 900 |"} {
		if !strings.Contains(out, w) {
			t.Errorf("report lacks %q:\n%s", w, out)
		}
	}
}

func TestNoSudoNoHeader(t *testing.T) {
	r := sudoRig(t, "")
	r.cfg.PMUSudo = false
	if code := runSafe(t, r.cfg); code != 0 {
		t.Fatal(code)
	}
	if _, err := os.Stat(r.path("sudo.args")); err == nil {
		t.Error("sudo was run without --pmu-sudo")
	}
	if strings.Contains(r.out.String(), "PMU: counters read") {
		t.Error("header without --pmu-sudo")
	}
}

func TestPMUSudoRefused(t *testing.T) {
	r := sudoRig(t, "")
	// stdin must be the null device: a prompt could not be answered
	r.cfg.Sudo = r.script("sudo-refuse", "read -r x\necho 'sudo: a password is required' >&2\nexit 1\n")
	if code := runSafe(t, r.cfg); code != 0 {
		t.Fatalf("exit %d", code)
	}
	out := r.out.String()
	if !strings.Contains(out, "PMU unavailable (sudo -n refused: sudo: a password is required)") || strings.Contains(out, "| label | cycles:u") {
		t.Errorf("report:\n%s", out)
	}
}

func TestPMUSudoOutputRecreatedByRoot(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root reads everything")
	}
	// perf recreates the file 0000, as root would leave it 0600 root-owned
	r := sudoRig(t, `rm -f "$out"; : > "$out"; chmod 000 "$out"`)
	if code := runSafe(t, r.cfg); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if out := r.out.String(); !strings.Contains(out, "PMU unavailable (perf's output file is not readable by uid") {
		t.Errorf("report:\n%s", out)
	}
}

func TestPMUSudoNeedsEachProgram(t *testing.T) {
	r := sudoRig(t, "")
	t.Setenv("PATH", r.dir) // nothing named sudo, setpriv or env in there
	for _, c := range []struct {
		drop func(*Config)
		want string
	}{
		{func(c *Config) { c.Sudo = "" }, "needs sudo"},
		{func(c *Config) { c.Setpriv = "" }, "needs setpriv"},
		{func(c *Config) { c.EnvProg = "" }, "needs env"},
	} {
		cfg := r.cfg
		cfg.EnvProg = r.script("env-fake", "exec /usr/bin/env \"$@\"\n")
		c.drop(&cfg)
		if _, err := pmuSafe(t, &cfg); !errors.Is(err, ErrPMU) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", c.want, err)
		}
	}
}

func TestPMUSudoRefusesRoot(t *testing.T) {
	r := sudoRig(t, "")
	if _, err := (&r.cfg).sudoTools(0); !errors.Is(err, ErrPMU) || !strings.Contains(err.Error(), "as root") {
		t.Errorf("sudoTools(0): %v", err)
	}
	if _, err := (&r.cfg).sudoTools(1000); err != nil {
		t.Errorf("sudoTools(1000): %v", err)
	}
	if err := refuseRoot(0); !errors.Is(err, ErrPMU) || !strings.Contains(err.Error(), "as root") {
		t.Errorf("root: %v", err)
	}
	if err := refuseRoot(1000); err != nil {
		t.Errorf("uid 1000: %v", err)
	}
}

func TestToolAbsError(t *testing.T) {
	old := absPath
	t.Cleanup(func() { absPath = old })
	absPath = func(string) (string, error) { return "", errors.New("no cwd") }
	if _, err := tool("/bin/x", "sudo"); !errors.Is(err, ErrPMU) || !strings.Contains(err.Error(), "no cwd") {
		t.Errorf("abs error: %v", err)
	}
}

func TestReadable(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root reads everything")
	}
	r := newRig(t)
	ok := r.write("ok", "x")
	locked := r.write("locked", "x")
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	if err := readable(ok); err != nil {
		t.Errorf("readable file: %v", err)
	}
	if err := readable(locked); !errors.Is(err, os.ErrPermission) {
		t.Errorf("0000 file: %v", err)
	}
	if err := readable(r.path("absent")); err != nil {
		t.Errorf("absent file is the caller's to report: %v", err)
	}
}

func TestSudoChildEnv(t *testing.T) {
	if got := strings.Join(SudoChildEnv("relative"), " "); got != "GOMAXPROCS=1 PATH="+childPath {
		t.Errorf("relative HOME kept: %s", got)
	}
	if got := SudoChildEnv("/h\nX=1"); len(got) != 2 {
		t.Errorf("newline in HOME kept: %q", got)
	}
}
