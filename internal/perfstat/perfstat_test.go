package perfstat

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestParseArgs(t *testing.T) {
	for _, c := range []struct {
		args []string
		drop bool
		prog []string
		err  string
	}{
		{[]string{"--", "./x"}, false, []string{"./x"}, ""},
		{[]string{"--", "./x", "-a", "b=c", "--"}, false, []string{"./x", "-a", "b=c", "--"}, ""},
		{[]string{"--drop", "--", "/bin/true", "1"}, true, []string{"/bin/true", "1"}, ""},
		{nil, false, nil, "usage"},
		{[]string{"--"}, false, nil, "usage"},
		{[]string{"./x"}, false, nil, "usage"},
		{[]string{"-o", "/etc/passwd", "--", "./x"}, false, nil, "usage"},
		{[]string{"--drop"}, false, nil, "usage"},
		{[]string{"--drop", "./x"}, false, nil, "usage"},
		{[]string{"--", ""}, false, nil, "empty"},
		{[]string{"--", "a=b", "id"}, false, nil, "assignment"},
		{[]string{"--", "./a=b", "id"}, false, nil, "assignment"},
	} {
		drop, prog, err := func() (drop bool, prog []string, err error) {
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("%q: ParseArgs panicked: %v", c.args, r)
				}
			}()
			return ParseArgs(c.args)
		}()
		if c.err != "" {
			if err == nil || !strings.Contains(err.Error(), c.err) || prog != nil || drop {
				t.Errorf("%q: drop=%v prog=%q err=%v, want %q", c.args, drop, prog, err, c.err)
			}
			continue
		}
		if err != nil || drop != c.drop || !slices.Equal(prog, c.prog) {
			t.Errorf("%q: drop=%v prog=%q err=%v", c.args, drop, prog, err)
		}
	}
}

func TestParseIDs(t *testing.T) {
	for _, c := range []struct {
		uid, gid string
		u, g     int
		err      string
	}{
		{"1000", "1001", 1000, 1001, ""},
		{"1", "1", 1, 1, ""},
		{"", "1000", 0, 0, "SUDO_UID is not set"},
		{"1000", "", 0, 0, "SUDO_GID is not set"},
		{"0", "1000", 0, 0, "SUDO_UID is 0"},
		{"1000", "0", 0, 0, "SUDO_GID is 0"},
		{"00", "1000", 0, 0, "SUDO_UID is 0"},
		{"abc", "1000", 0, 0, "not a number"},
		{"1000", "-1", 0, 0, "not a number"},
		{"+5", "1000", 0, 0, "not a number"},
		{"1000 ", "1000", 0, 0, "not a number"},
		{"99999999999", "1000", 0, 0, "not a valid id"},
		{"1000", "4294967295", 0, 0, "not a valid id"},
	} {
		u, g, err := ParseIDs(env(map[string]string{"SUDO_UID": c.uid, "SUDO_GID": c.gid}))
		if c.err != "" {
			if err == nil || !strings.Contains(err.Error(), c.err) || u != 0 || g != 0 {
				t.Errorf("%q/%q: %d %d %v, want %q", c.uid, c.gid, u, g, err, c.err)
			}
			continue
		}
		if err != nil || u != c.u || g != c.g {
			t.Errorf("%q/%q: %d %d %v", c.uid, c.gid, u, g, err)
		}
	}
}

func TestPerfArgvFixedEvents(t *testing.T) {
	p := Paths{Perf: "/P/perf", Self: "/S/self"}
	got := perfArgv(p, []string{"./x", "-y"})
	want := []string{"/P/perf", "stat", "-x,", "-e", "cycles:u,cycles:k,page-faults,instructions:u", "--log-fd", "3", "--", "/S/self", "--drop", "--", "./x", "-y"}
	if !slices.Equal(got, want) {
		t.Errorf("perf argv\n got %q\nwant %q", got, want)
	}
	// the caller's words only ever come after the last fixed "--"
	if i := slices.Index(got, "./x"); i != len(got)-2 || got[i-1] != "--" {
		t.Errorf("program not last: %q", got)
	}
}

func TestDropArgvByContent(t *testing.T) {
	p := Paths{Setpriv: "/S/setpriv", Env: "/E/env"}
	a := dropArgv(p, 1000, 1001, []string{"./x", "--reuid=0", "A=B"})
	if a[0] != "/S/setpriv" {
		t.Errorf("argv0 %q", a[0])
	}
	i := slices.Index(a, "/E/env")
	if i < 0 {
		t.Fatalf("no env: %q", a)
	}
	setpriv, rest := a[1:i], a[i:]
	for _, w := range []string{"--reuid=1000", "--regid=1001", "--init-groups", "--inh-caps=-all", "--bounding-set=-all", "--no-new-privs"} {
		if !slices.Contains(setpriv, w) {
			t.Errorf("setpriv lacks %s: %q", w, setpriv)
		}
	}
	if setpriv[len(setpriv)-1] != "--" {
		t.Errorf("setpriv options not closed by --: %q", setpriv)
	}
	if want := []string{"/E/env", "-i", "GOMAXPROCS=1", "PATH=" + ChildPath, "./x", "--reuid=0", "A=B"}; !slices.Equal(rest, want) {
		t.Errorf("env part\n got %q\nwant %q", rest, want)
	}
	for _, s := range setpriv {
		if strings.Contains(s, "=0") && s != "--bounding-set=-all" {
			t.Errorf("a uid or gid 0 leaked: %q", setpriv)
		}
	}
}

// The env half of the drop line, run for real: a "--" before the program, which
// env(1) would try to execute, broke the first real run.
func TestDropArgvEnvHalfRuns(t *testing.T) {
	if _, err := os.Stat("/usr/bin/env"); err != nil {
		t.Skip("no /usr/bin/env")
	}
	t.Setenv("SECRET_TOKEN", "hunter2")
	a := dropArgv(Paths{Setpriv: "setpriv", Env: "/usr/bin/env"}, 1, 1, []string{"/bin/sh", "-c", "echo $GOMAXPROCS:$SECRET_TOKEN:$PATH"})
	i := slices.Index(a, "/usr/bin/env")
	out, err := exec.Command(a[i], a[i+1:]...).Output()
	if err != nil || strings.TrimSpace(string(out)) != "1::"+ChildPath {
		t.Errorf("env half printed %q, %v", out, err)
	}
}

func TestEventsAreFour(t *testing.T) {
	if got := strings.Join(Events, ","); got != "cycles:u,cycles:k,page-faults,instructions:u" {
		t.Errorf("events %s", got)
	}
}

func script(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestRunRefusals(t *testing.T) {
	ids := env(map[string]string{"SUDO_UID": "1000", "SUDO_GID": "1000"})
	for _, c := range []struct {
		name string
		euid int
		args []string
		env  func(string) string
		want string
	}{
		{"not root", 1000, []string{"--", "./x"}, ids, "must run as root"},
		{"no program", 0, []string{"--"}, ids, "usage"},
		{"drop is internal", 0, []string{"--drop", "--", "./x"}, ids, "internal"},
		{"no sudo", 0, []string{"--", "./x"}, env(nil), "SUDO_UID is not set"},
		{"sudo as root", 0, []string{"--", "./x"}, env(map[string]string{"SUDO_UID": "0", "SUDO_GID": "0"}), "SUDO_UID is 0"},
	} {
		var out, errb bytes.Buffer
		if code := Run(Default, c.args, c.env, c.euid, &out, &errb); code != 2 || !strings.Contains(errb.String(), c.want) || out.Len() != 0 {
			t.Errorf("%s: code %d out %q err %q", c.name, code, out.String(), errb.String())
		}
	}
}

func TestDropRefusals(t *testing.T) {
	ids := env(map[string]string{"SUDO_UID": "1000", "SUDO_GID": "1000"})
	for _, c := range []struct {
		name string
		euid int
		args []string
		env  func(string) string
		want string
	}{
		{"not root", 1000, []string{"--drop", "--", "./x"}, ids, "must run as root"},
		{"not the internal stage", 0, []string{"--", "./x"}, ids, "not the internal stage"},
		{"no program", 0, []string{"--drop", "--"}, ids, "usage"},
		{"no sudo ids", 0, []string{"--drop", "--", "./x"}, env(nil), "SUDO_UID is not set"},
		{"uid 0", 0, []string{"--drop", "--", "./x"}, env(map[string]string{"SUDO_UID": "0", "SUDO_GID": "5"}), "SUDO_UID is 0"},
	} {
		var errb bytes.Buffer
		if code := Drop(Default, c.args, c.env, c.euid, &errb); code != 2 || !strings.Contains(errb.String(), c.want) {
			t.Errorf("%s: code %d err %q", c.name, code, errb.String())
		}
	}
}

func TestRunForwardsCountersAndPassesOnlyTheIDs(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX only: a /bin/sh script as perf, and fd 3 through ExtraFiles")
	}
	dir := t.TempDir()
	seen := filepath.Join(dir, "seen")
	perf := script(t, dir, "perf", `env > `+seen+`.env
echo "$@" > `+seen+`.args
echo "$@" | grep -q -- '--log-fd 3' || exit 9
echo "5,,cycles:u,1,100.00," >&3
echo "9,,page-faults,1,100.00," >&3
ls /dev/fd > `+seen+`.fds
exit 7
`)
	p := Paths{Perf: perf, Self: "/S/self", Setpriv: "/x", Env: "/y"}
	var out, errb bytes.Buffer
	t.Setenv("SECRET_TOKEN", "hunter2")
	code := Run(p, []string{"--", "./x", "a"}, env(map[string]string{"SUDO_UID": "1234", "SUDO_GID": "4321"}), 0, &out, &errb)
	if code != 7 {
		t.Errorf("exit %d, want perf's 7; err %q", code, errb.String())
	}
	if want := Marker + "\n5,,cycles:u,1,100.00,\n9,,page-faults,1,100.00,\n"; out.String() != want {
		t.Errorf("stdout %q, want %q", out.String(), want)
	}
	e, err := os.ReadFile(seen + ".env")
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, l := range strings.Split(strings.TrimSpace(string(e)), "\n") {
		keys = append(keys, strings.SplitN(l, "=", 2)[0])
	}
	for _, k := range keys {
		if k != "PATH" && k != "SUDO_UID" && k != "SUDO_GID" && k != "PWD" && k != "SHLVL" && k != "_" && k != "OLDPWD" {
			t.Errorf("perf got the variable %s", k)
		}
	}
	if strings.Contains(string(e), "hunter2") || !strings.Contains(string(e), "SUDO_UID=1234") || !strings.Contains(string(e), "SUDO_GID=4321") {
		t.Errorf("perf env:\n%s", e)
	}
	a, _ := os.ReadFile(seen + ".args")
	if got := strings.TrimSpace(string(a)); got != "stat -x, -e cycles:u,cycles:k,page-faults,instructions:u --log-fd 3 -- /S/self --drop -- ./x a" {
		t.Errorf("perf args %q", got)
	}
}

func TestRunPerfMissing(t *testing.T) {
	var out, errb bytes.Buffer
	p := Paths{Perf: filepath.Join(t.TempDir(), "absent"), Self: "/S"}
	code := Run(p, []string{"--", "./x"}, env(map[string]string{"SUDO_UID": "1000", "SUDO_GID": "1000"}), 0, &out, &errb)
	if code != 2 || !strings.Contains(errb.String(), "absent") || out.String() != Marker+"\n" {
		t.Errorf("code %d out %q err %q", code, out.String(), errb.String())
	}
}

func TestRunPipeFailure(t *testing.T) {
	old := osPipe
	osPipe = func() (*os.File, *os.File, error) { return nil, nil, errors.New("no pipes left") }
	t.Cleanup(func() { osPipe = old })
	var out, errb bytes.Buffer
	code := Run(Paths{Perf: "/nonexistent"}, []string{"--", "./x"}, env(map[string]string{"SUDO_UID": "1000", "SUDO_GID": "1000"}), 0, &out, &errb)
	if code != 2 || !strings.Contains(errb.String(), "no pipes left") || out.Len() != 0 {
		t.Errorf("code %d out %q err %q", code, out.String(), errb.String())
	}
}

func FuzzParseArgs(f *testing.F) {
	f.Add("--\x00./x")
	f.Add("--drop\x00--\x00./x\x00a=b")
	f.Add("--\x00a=b\x00id")
	f.Add("-o\x00/etc/shadow\x00--\x00./x")
	f.Add("")
	f.Fuzz(func(t *testing.T, joined string) {
		args := strings.Split(joined, "\x00")
		drop, prog, err := ParseArgs(args)
		if err != nil {
			if prog != nil || drop {
				t.Fatalf("error with results: %v %q", drop, prog)
			}
			return
		}
		if len(prog) == 0 || prog[0] == "" || strings.Contains(prog[0], "=") {
			t.Fatalf("accepted %q -> %q", args, prog)
		}
		// the program is exactly the words after the first "--"
		i := slices.Index(args, "--")
		if i < 0 || !slices.Equal(args[i+1:], prog) {
			t.Fatalf("program %q is not the tail of %q", prog, args)
		}
		a := dropArgv(Default, 1, 1, prog)
		if !slices.Equal(a[len(a)-len(prog):], prog) || a[len(a)-len(prog)-1] != "PATH="+ChildPath {
			t.Fatalf("program not last in %q", a)
		}
		pa := perfArgv(Paths{Perf: "p", Self: "s"}, prog)
		if !slices.Equal(pa[len(pa)-len(prog):], prog) {
			t.Fatalf("program not last in %q", pa)
		}
	})
}

func FuzzParseIDs(f *testing.F) {
	f.Add("1000", "1000")
	f.Add("0", "0")
	f.Add("-1", "+1")
	f.Add("", "")
	f.Fuzz(func(t *testing.T, u, g string) {
		uid, gid, err := ParseIDs(env(map[string]string{"SUDO_UID": u, "SUDO_GID": g}))
		if err != nil {
			if uid != 0 || gid != 0 {
				t.Fatalf("error with ids %d %d", uid, gid)
			}
			return
		}
		if uid <= 0 || gid <= 0 || strconvItoa(uid) != strings.TrimLeft(u, "0") || strconvItoa(gid) != strings.TrimLeft(g, "0") {
			t.Fatalf("accepted %q %q as %d %d", u, g, uid, gid)
		}
	})
}

func strconvItoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for ; n > 0; n /= 10 {
		b = append([]byte{byte('0' + n%10)}, b...)
	}
	return string(b)
}
