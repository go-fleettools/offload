package startbench

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/go-fleettools/offload/internal/perfstat"
)

// wrapperBody is a fake root wrapper: it records its argv, prints the marker
// and the counters like the real one, then runs the program (stdout to null).
const wrapperBody = `printf '%%s\n' "$@" > %s
[ "$1" = -- ] || exit 2
shift
echo '` + perfstat.Marker + `'
printf '1000,,cycles:u,1,100.00,,\n2000,,cycles:k,1,100.00,,\n7,,page-faults,1,100.00,,\n900,,instructions:u,1,100.00,,\n'
%s
"$@" >/dev/null
`

// sudoRig is a rig whose sudo and wrapper are fakes. The fake sudo drops -n,
// RECORDS the environment it was started with and does not reset it, so what
// startbench passes on is what the wrapper sees.
func sudoRig(t *testing.T, wrapperExtra string) *rig {
	r := newRig(t)
	a := r.script("a", "env > envdump\n")
	b := r.script("b", "env > envdump\n# differs\n")
	r.specs("a", a, "b", b, "a2", a)
	r.cfg.PMUSudo = true
	r.cfg.Perf = "/nonexistent/perf-is-never-run-by-startbench-under-sudo"
	r.cfg.Wrapper = r.script("wrapper-fake", fmt.Sprintf(wrapperBody, r.path("wrapper.args"), wrapperExtra))
	r.cfg.Sudo = r.script("sudo-fake", `printf '%s\n' "$@" > `+r.path("sudo.args")+`
env > `+r.path("sudo.env")+`
[ "$1" = -n ] || exit 2
shift
exec "$@"
`)
	return r
}

func lines(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

func TestPMUSudoArgvEnvAndHeader(t *testing.T) {
	t.Setenv("SECRET_TOKEN", "hunter2")
	t.Setenv("HOME", "/home/x")
	r := sudoRig(t, "")
	if code := runSafe(t, r.cfg); code != 0 {
		t.Fatalf("exit %d: %s", code, r.err.String())
	}
	// sudo's argv: -n, the wrapper, --, the program: the events, perf's path
	// and the drop are the wrapper's, none of them is passed here
	sargs := lines(t, r.path("sudo.args"))
	if len(sargs) != 4 || sargs[0] != "-n" || sargs[1] != r.cfg.Wrapper || sargs[2] != "--" {
		t.Fatalf("sudo argv %q", sargs)
	}
	for _, a := range sargs {
		for _, bad := range []string{"perf", "setpriv", "-e", "-o", "--reuid", "cycles"} {
			if strings.Contains(a, bad) && a != r.cfg.Wrapper && !strings.HasPrefix(a, r.dir) {
				t.Errorf("sudo argv holds %q: %q", bad, sargs)
			}
		}
	}
	if !strings.HasPrefix(sargs[3], "/") {
		t.Errorf("program %q is not absolute", sargs[3])
	}
	wargs := lines(t, r.path("wrapper.args"))
	if wargs[0] != "--" || len(wargs) != 2 || wargs[1] != sargs[3] {
		t.Errorf("wrapper argv %q", wargs)
	}
	// the environment sudo itself was started with: PATH and nothing else of
	// the caller's (the fake sudo does not reset it, a real one would)
	var got []string
	for _, l := range lines(t, r.path("sudo.env")) {
		k, _, _ := strings.Cut(l, "=")
		if k != "PWD" && k != "SHLVL" && k != "_" && k != "OLDPWD" {
			got = append(got, l)
		}
	}
	if !slices.Equal(got, []string{"PATH=" + childPath}) {
		t.Errorf("environment passed to sudo: %q", got)
	}
	all, _ := os.ReadFile(r.path("sudo.env"))
	if strings.Contains(string(all), "hunter2") || strings.Contains(string(all), "SECRET_TOKEN") {
		t.Errorf("the caller's environment reached sudo:\n%s", all)
	}
	out := r.out.String()
	for _, w := range []string{"PMU: counters read by the root wrapper offload-perfstat under `sudo -n`", fmt.Sprintf("uid=%d gid=%d", os.Getuid(), os.Getgid()), "only the differences between labels are meaningful", "| a | 1000 | 2000 | 7 | 900 |"} {
		if !strings.Contains(out, w) {
			t.Errorf("report lacks %q:\n%s", w, out)
		}
	}
}

func TestNoSudoNoHeader(t *testing.T) {
	r := sudoRig(t, "")
	r.cfg.PMUSudo = false
	r.cfg.Perf = r.script("perf-fake", `while [ "$1" != -- ]; do if [ "$1" = -o ]; then out=$2; fi; shift; done; shift
printf '1000,,cycles:u,1,100.00,,\n2000,,cycles:k,1,100.00,,\n7,,page-faults,1,100.00,,\n900,,instructions:u,1,100.00,,\n' > "$out"
exec "$@"
`)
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
	if !strings.Contains(out, "PMU unavailable") || !strings.Contains(out, "did not run") || !strings.Contains(out, "sudo: a password is required") || strings.Contains(out, "| label | cycles:u") {
		t.Errorf("report:\n%s", out)
	}
}

// The measured program's own stderr, "sudo:" included, is neither a refusal
// nor a pass: only the wrapper's marker on stdout says the wrapper ran.
func TestPMUSudoProgramStderrIsNotARefusal(t *testing.T) {
	r := sudoRig(t, "echo 'sudo: spoofed' >&2")
	if code := runSafe(t, r.cfg); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if out := r.out.String(); strings.Contains(out, "did not run") || !strings.Contains(out, "| a | 1000 |") {
		t.Errorf("a program's stderr was taken for a refusal:\n%s", out)
	}
}

func TestPMUSudoNoMarkerIsRefused(t *testing.T) {
	r := sudoRig(t, "")
	// a "wrapper" (any program sudo lets through) that prints counters but no marker
	r.cfg.Wrapper = r.script("not-the-wrapper", `printf '1000,,cycles:u,1,100.00,,\n2000,,cycles:k,1,100.00,,\n7,,page-faults,1,100.00,,\n900,,instructions:u,1,100.00,,\n'`+"\n")
	if code := runSafe(t, r.cfg); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if out := r.out.String(); !strings.Contains(out, "did not run") || strings.Contains(out, "| a | 1000 |") {
		t.Errorf("report:\n%s", out)
	}
}

func TestPMUSudoPerfFailureAfterMarker(t *testing.T) {
	r := sudoRig(t, "")
	r.cfg.Wrapper = r.script("wrapper-noperf", "echo '"+perfstat.Marker+"'\necho 'perf: no PMU' >&2\nexit 2\n")
	if code := runSafe(t, r.cfg); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if out := r.out.String(); !strings.Contains(out, "PMU unavailable") || !strings.Contains(out, "perf: no PMU") || strings.Contains(out, "did not run") {
		t.Errorf("report:\n%s", out)
	}
}

func TestPMUSudoPerfFailureIsNamed(t *testing.T) {
	r := sudoRig(t, "")
	r.cfg.Wrapper = r.script("wrapper-noperf2", "echo '"+perfstat.Marker+"'\nexit 2\n")
	if _, err := pmuSafe(t, &r.cfg); !errors.Is(err, ErrPMU) || !strings.Contains(err.Error(), "perf stat failed") {
		t.Errorf("exit 2 after the marker: %v", err)
	}
	// the wrapper succeeded but printed nothing parsable: not a perf failure
	r.cfg.Wrapper = r.script("wrapper-garbage", "echo '"+perfstat.Marker+"'\necho garbage\n")
	if _, err := pmuSafe(t, &r.cfg); err == nil || strings.Contains(err.Error(), "perf stat failed") {
		t.Errorf("exit 0 with garbage: %v", err)
	}
}

func TestPMUSudoStdinUnreadable(t *testing.T) {
	r := sudoRig(t, "")
	r.cfg.Stdin = filepath.Join(r.dir, "no-such-stdin")
	if _, err := pmuSafe(t, &r.cfg); err == nil || !strings.Contains(err.Error(), "no-such-stdin") {
		t.Errorf("unreadable stdin: %v", err)
	}
}

func TestPMUSudoNeedsSudo(t *testing.T) {
	r := sudoRig(t, "")
	t.Setenv("PATH", r.dir) // nothing named sudo in there
	cfg := r.cfg
	cfg.Sudo = ""
	if _, err := pmuSafe(t, &cfg); !errors.Is(err, ErrPMU) || !strings.Contains(err.Error(), "needs sudo") {
		t.Errorf("no sudo: %v", err)
	}
}

func TestPMUSudoWrapperMustBeAbsolute(t *testing.T) {
	r := sudoRig(t, "")
	r.cfg.Wrapper = "bin/offload-perfstat"
	if _, err := pmuSafe(t, &r.cfg); !errors.Is(err, ErrPMU) || !strings.Contains(err.Error(), "absolute") {
		t.Errorf("relative wrapper: %v", err)
	}
	if _, err := os.Stat(r.path("sudo.args")); err == nil {
		t.Error("sudo ran with a relative wrapper")
	}
}

func TestWrapperDefault(t *testing.T) {
	c := Config{}
	if w, err := c.wrapperPath(); err != nil || w != perfstat.DefaultPath || !strings.HasPrefix(w, "/") {
		t.Errorf("default wrapper %q %v", w, err)
	}
	if got := sudoArgv("/s", "/w", []string{"/p", "x"}); !slices.Equal(got, []string{"/s", "-n", "/w", "--", "/p", "x"}) {
		t.Errorf("sudoArgv %q", got)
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

func TestCapBufBounds(t *testing.T) {
	c := &capBuf{max: 5}
	for _, s := range []string{"abc", "defgh", "ij"} {
		if n, err := c.Write([]byte(s)); n != len(s) || err != nil {
			t.Fatalf("Write(%q) = %d, %v", s, n, err)
		}
	}
	if c.b.String() != "abcde" {
		t.Errorf("kept %q", c.b.String())
	}
}

func TestPerfEventsAreTheWrappers(t *testing.T) {
	if !slices.Equal(PerfEvents, perfstat.Events) {
		t.Errorf("%q != %q", PerfEvents, perfstat.Events)
	}
}
