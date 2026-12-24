package cli

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-fleettools/offload/internal/agent"
	"github.com/go-fleettools/offload/internal/client"
	"github.com/go-fleettools/offload/internal/perfstat"
	"github.com/go-fleettools/offload/internal/startbench"
	"github.com/go-fleettools/offload/internal/wire"
)

func noELF(t *testing.T) {
	t.Helper()
	old := elfCheck
	elfCheck = func(string) error { return nil }
	t.Cleanup(func() { elfCheck = old })
}

// skipWindows skips a test that needs the POSIX shell launcher.
func skipWindows(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("startbench is POSIX-only: refused on windows, see TestStartbenchRefusesWindows")
	}
}

// TestStartbenchRefusesWindows: on Windows the command is a usage error (64)
// that names the reason, before the host is contacted and before any directory
// is created (the launcher cache, the working directory).
func TestStartbenchRefusesWindows(t *testing.T) {
	old := hostOS
	hostOS = "windows"
	t.Cleanup(func() { hostOS = old })
	cache := t.TempDir()
	for _, k := range []string{"HOME", "XDG_CACHE_HOME", "LocalAppData"} {
		t.Setenv(k, cache)
	}
	work := t.TempDir()
	tr := &scripted{}
	root := NewRoot(Deps{
		Transport:  func(*Options) (client.Transport, error) { return tr, nil },
		Getwd:      func() (string, error) { return work, nil },
		Getenv:     onHost,
		Version:    "v0.0.0",
		DriverPath: "/stub/driver",
	})
	var so, se bytes.Buffer
	root.SetOut(&so)
	root.SetErr(&se)
	root.SetArgs([]string{"startbench", "--aa", "x,y", "x=./a", "y=./b"})
	err := safely(func() error { return root.ExecuteContext(context.Background()) })
	if err == nil || exitCode(err) != wire.CodeUsage {
		t.Fatalf("want exit %d, got %v", wire.CodeUsage, err)
	}
	for _, w := range []string{"POSIX", "Windows", "sh-script drivers", "taskset", "perf"} {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("the message lacks %q: %v", w, err)
		}
	}
	if tr.started != 0 {
		t.Errorf("the host was contacted %d times", tr.started)
	}
	for _, d := range []string{cache, work} {
		if ents, rerr := os.ReadDir(d); rerr != nil || len(ents) != 0 {
			t.Errorf("%s was touched: %v %v", d, ents, rerr)
		}
	}
	if !strings.Contains(startbenchLong, "POSIX hosts only; refused on Windows.") {
		t.Error("the help does not say the command is POSIX-only")
	}
}

func sbScript(t *testing.T, dir, name, body string) string {
	t.Helper()
	skipWindows(t)
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// runSB runs `offload startbench` against tr with a stub driver path.
func runSB(t *testing.T, dir string, tr client.Transport, args ...string) (string, string, error) {
	t.Helper()
	skipWindows(t)
	root := NewRoot(Deps{
		Transport:  func(*Options) (client.Transport, error) { return tr, nil },
		Getwd:      func() (string, error) { return dir, nil },
		Getenv:     onHost,
		Version:    "v0.0.0",
		DriverPath: "/stub/driver",
	})
	var so, se bytes.Buffer
	root.SetOut(&so)
	root.SetErr(&se)
	root.SetArgs(append([]string{"startbench"}, args...))
	err := safely(func() error { return root.ExecuteContext(context.Background()) })
	return so.String(), se.String(), err
}

func TestStartbenchPassesPMUSudoToTheHost(t *testing.T) {
	noELF(t)
	d := t.TempDir()
	a := sbScript(t, d, "a", "echo a\n")
	for _, c := range []struct {
		on      bool
		wrapper string // "" = not given
		want    string // expected --pmu-wrapper value on the host, "" = none
	}{
		{false, "", ""},
		{true, "", ""},
		{true, perfstat.DefaultPath, ""},
		{true, "/opt/w/offload-perfstat", "/opt/w/offload-perfstat"},
		{false, "/opt/w/offload-perfstat", ""},
	} {
		tr := &scripted{}
		var args []string
		if c.on {
			args = append(args, "--pmu-sudo")
		}
		if c.wrapper != "" {
			args = append(args, "--pmu-wrapper", c.wrapper)
		}
		args = append(args, "--copies", "1", "x="+a, "y="+a)
		if _, _, err := runSB(t, d, tr, args...); err != nil {
			t.Fatal(err)
		}
		if got := slices.Contains(tr.hello.Args, "--pmu-sudo"); got != c.on {
			t.Errorf("%+v: host args %q", c, tr.hello.Args)
		}
		i := slices.Index(tr.hello.Args, "--pmu-wrapper")
		switch {
		case c.want == "" && i >= 0:
			t.Errorf("%+v: --pmu-wrapper passed: %q", c, tr.hello.Args)
		case c.want != "" && (i < 0 || i+1 >= len(tr.hello.Args) || tr.hello.Args[i+1] != c.want):
			t.Errorf("%+v: --pmu-wrapper missing: %q", c, tr.hello.Args)
		}
	}
}

func TestStartbenchRefusesWithoutAA(t *testing.T) {
	noELF(t)
	d := t.TempDir()
	a := sbScript(t, d, "a", "echo a\n")
	b := sbScript(t, d, "b", "echo b\n")
	tr := &scripted{}
	_, _, err := runSB(t, d, tr, "--copies", "1", "x="+a, "y="+b)
	if exitCode(err) != startbench.ExitNoAA || tr.started != 0 {
		t.Fatalf("exit %v, connections %d: the host must not be contacted", err, tr.started)
	}
	if !strings.Contains(err.Error(), "no A/A control") {
		t.Fatal(err)
	}
	// the same file twice is the control, and a declared pair is too
	if _, _, err = runSB(t, d, tr, "--copies", "1", "x="+a, "y="+a); err != nil {
		t.Fatal(err)
	}
	if _, _, err = runSB(t, d, tr, "--copies", "1", "x="+a, "y="+b, "--aa", "x,y"); err != nil {
		t.Fatal(err)
	}
	// the same file with different arguments is NOT a twin
	n := tr.started
	_, _, err = runSB(t, d, tr, "--copies", "1", "x="+a+" --help", "y="+a+" --version")
	if exitCode(err) != startbench.ExitNoAA || tr.started != n {
		t.Fatalf("same sha256, other arguments: exit %v", err)
	}
	// with copies, the copies of one variant are the control
	if _, _, err = runSB(t, d, tr, "--copies", "2", "x="+a, "y="+b); err != nil {
		t.Fatalf("copies are an A/A control: %v", err)
	}
	// but not with a single one, and the counts are validated
	for _, bad := range [][]string{{"--copies", "0"}, {"--runs", "0"}, {"--copies", "65"}, {"--copies", "200"}} {
		if _, _, err = runSB(t, d, tr, append(bad, "x="+a, "y="+a)...); exitCode(err) != wire.CodeUsage {
			t.Errorf("%v: want usage error, got %v", bad, err)
		}
	}
}

func TestStartbenchRequest(t *testing.T) {
	noELF(t)
	d := t.TempDir() // not a module: nothing of a tree is needed
	sbScript(t, d, "a", "echo a\n")
	b := sbScript(t, d, "b", "echo b\n")
	if err := os.MkdirAll(filepath.Join(d, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(d, "sub", "fx"), []byte("1"), 0o644)
	os.WriteFile(filepath.Join(d, "in"), []byte("2"), 0o644)
	other := filepath.Join(t.TempDir(), "abs.dat")
	os.WriteFile(other, []byte("3"), 0o644)
	os.WriteFile(filepath.Join(d, "up"), []byte("4"), 0o644)
	tr := &scripted{}
	_, _, err := runSB(t, d, tr, "--rounds", "7", "--warmup", "2", "--copies", "2", "--runs", "4", "--seed", "9", "--max-load", "3.5",
		"--baseline", "y", "--aa", "x,z", "--file", "sub/fx", "--file", other, "--file", "up", "--stdin", "in",
		"x=a -v 1", "y="+b+" k", "z=./a")
	if err != nil {
		t.Fatal(err)
	}
	h := tr.hello
	if h.Op != "exec" || h.Cores != 1 || h.MaxLoad != 3.5 {
		t.Errorf("hello %+v", h)
	}
	want := []string{".offload-bin/startbench.sh", "--rounds", "7", "--warmup", "2", "--copies", "2", "--runs", "4", "--seed", "9", "--max-load", "3.5",
		"--baseline", "y", "--aa", "x,z", "--stdin", "stdin", "x=bin-0-a -v 1", "y=bin-1-b k", "z=bin-0-a"}
	if !slices.Equal(h.Args, want) {
		t.Errorf("args\n got %q\nwant %q", h.Args, want)
	}
	var paths []string
	for _, e := range h.Manifest {
		paths = append(paths, e.Path)
	}
	slices.Sort(paths)
	wantPaths := []string{".offload-bin/bin-0-a", ".offload-bin/bin-1-b", ".offload-bin/files/abs.dat",
		".offload-bin/files/sub/fx", ".offload-bin/files/up", ".offload-bin/startbench.sh", ".offload-bin/stdin"}
	if !slices.Equal(paths, wantPaths) {
		t.Errorf("manifest\n got %q\nwant %q", paths, wantPaths)
	}
}

func TestStartbenchUsage(t *testing.T) {
	d := t.TempDir()
	a := sbScript(t, d, "a", "echo a\n")
	os.WriteFile(filepath.Join(d, "dir-not-file"+"x"), []byte("x"), 0o644)
	if err := os.Mkdir(filepath.Join(d, "adir"), 0o755); err != nil {
		t.Fatal(err)
	}
	// not an ELF file: refused before any connection
	tr := &scripted{}
	if _, _, err := runSB(t, d, tr, "x="+a, "y="+a); exitCode(err) != wire.CodeUsage || !strings.Contains(err.Error(), "GOOS=linux") {
		t.Fatalf("script accepted: %v", err)
	}
	noELF(t)
	for name, args := range map[string][]string{
		"one command":   {"x=" + a},
		"no command":    {},
		"bad label":     {"x$y=" + a, "y=" + a},
		"dup label":     {"x=" + a, "x=" + a},
		"no program":    {"x=", "y=" + a},
		"missing prog":  {"x=" + a, "y=" + filepath.Join(d, "nope")},
		"bad baseline":  {"--baseline", "q", "x=" + a, "y=" + a},
		"bad aa":        {"--aa", "x", "x=" + a, "y=" + a},
		"aa unknown":    {"--aa", "x,q", "x=" + a, "y=" + a},
		"zero rounds":   {"--rounds", "0", "x=" + a, "y=" + a},
		"neg warmup":    {"--warmup", "-1", "x=" + a, "y=" + a},
		"file missing":  {"--file", "nope", "x=" + a, "y=" + a},
		"file is a dir": {"--file", "adir", "x=" + a, "y=" + a},
		"dup file":      {"--file", "dir-not-filex", "--file", "./dir-not-filex", "x=" + a, "y=" + a},
		"stdin missing": {"--stdin", "nope", "x=" + a, "y=" + a},
		"stdin is dir":  {"--stdin", "adir", "x=" + a, "y=" + a},
		"bad max-load":  {"--max-load", "lots", "x=" + a, "y=" + a},
	} {
		tr := &scripted{}
		if _, _, err := runSB(t, d, tr, args...); exitCode(err) != wire.CodeUsage || tr.started != 0 {
			t.Errorf("%s: %v (connections %d)", name, err, tr.started)
		}
	}
}

func TestDriverProgram(t *testing.T) {
	p, err := driverProgram(Deps{}, &client.SSH{Agent: "v1.2.3-x+y"})
	if err != nil || p != "$HOME/.cache/offload/bin/v1.2.3-x+y/offload" {
		t.Fatalf("%q %v", p, err)
	}
	if p, err = driverProgram(Deps{DriverPath: "/a/b_c/offload"}, &scripted{}); err != nil || p != "/a/b_c/offload" {
		t.Fatalf("%q %v", p, err)
	}
	for name, c := range map[string]struct {
		d  Deps
		tr client.Transport
	}{
		"not ssh":       {Deps{}, &scripted{}},
		"agent quote":   {Deps{}, &client.SSH{Agent: `v1"; rm -rf ~ #`}},
		"agent empty":   {Deps{}, &client.SSH{}},
		"driver quote":  {Deps{DriverPath: `/a"b`}, &scripted{}},
		"driver dollar": {Deps{DriverPath: `/a$b`}, &scripted{}},
	} {
		if err := safely(func() error { _, err := driverProgram(c.d, c.tr); return err }); exitCode(err) != wire.CodeUsage {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestWriteLauncher(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	p, cleanup, err := launcherSafe("/x/offload")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(p)
	want := "#!/bin/sh\nexec \"/x/offload\" startbench-run --bin-dir \"$(dirname \"$0\")\" \"$@\"\n"
	if string(b) != want {
		t.Fatalf("%q", b)
	}
	cleanup()
	if _, err := os.Stat(p); err == nil {
		t.Fatal("the launcher stayed behind")
	}
}

// host builds the fake /proc and /sys the driver reads.
func host(t *testing.T, load string) string {
	t.Helper()
	r := t.TempDir()
	for f, body := range map[string]string{
		"proc/loadavg": load, "proc/self/status": "Cpus_allowed_list:\t2-3\n", "proc/cpuinfo": "model name\t: T\n",
		"proc/sys/kernel/osrelease": "6.8\n", "sys/devices/system/cpu/cpu2/topology/thread_siblings_list": "2-3\n",
	} {
		p := filepath.Join(r, f)
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte(body), 0o644)
	}
	return r
}

func runDriver(t *testing.T, args ...string) (string, string, error) {
	t.Helper()
	skipWindows(t)
	root := NewRoot(Deps{Getwd: os.Getwd, Getenv: onHost, Version: "v0.0.0"})
	var so, se bytes.Buffer
	root.SetOut(&so)
	root.SetErr(&se)
	root.SetArgs(append([]string{"startbench-run"}, args...))
	err := safely(func() error { return root.ExecuteContext(context.Background()) })
	return so.String(), se.String(), err
}

func TestStartbenchRunCommand(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell scripts")
	}
	bin := t.TempDir()
	sbScript(t, bin, "bin-0-a", "cat fx > seen-fx\ncat > seen-stdin\n")
	sbScript(t, bin, "bin-1-b", "exit 0\n")
	os.MkdirAll(filepath.Join(bin, "files"), 0o755)
	os.WriteFile(filepath.Join(bin, "files", "fx"), []byte("fixture"), 0o644)
	os.WriteFile(filepath.Join(bin, "stdin"), []byte("input"), 0o644)
	root := host(t, "0.10 0 0 1/1 1\n")
	base := []string{"--bin-dir", bin, "--root", root, "--rounds", "3", "--warmup", "1", "--seed", "4", "--stdin", "stdin"}

	so, se, err := runDriver(t, append(slices.Clone(base), "--aa", "p,q", "p=bin-0-a", "q=bin-0-a", "r=bin-1-b")...)
	if err != nil {
		t.Fatalf("%v: %s", err, se)
	}
	for _, w := range []string{"A/A pairs: p/q", "| r | ", "seed 4", "load: 0.10 at start"} {
		if !strings.Contains(so, w) {
			t.Errorf("missing %q in\n%s", w, so)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(bin, "files", "seen-fx")); string(b) != "fixture" {
		t.Errorf("the fixture was not in the working directory: %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(bin, "files", "seen-stdin")); string(b) != "input" {
		t.Errorf("stdin: %q", b)
	}

	// no pair: 78 and nothing reported
	so, _, err = runDriver(t, append(slices.Clone(base), "p=bin-0-a", "r=bin-1-b")...)
	if exitCode(err) != startbench.ExitNoAA || so != "" {
		t.Errorf("%v %q", err, so)
	}
	// host over the gate
	hot := host(t, "30.0 0 0 1/1 1\n")
	_, _, err = runDriver(t, "--bin-dir", bin, "--root", hot, "--max-load", "8", "p=bin-0-a", "q=bin-0-a")
	if exitCode(err) != startbench.ExitOverloaded {
		t.Errorf("%v", err)
	}
	for name, a := range map[string][]string{
		"bad spec": {"--aa", "p,q", "p", "q=bin-0-a"},
		"bad aa":   {"--aa", "p", "p=bin-0-a", "q=bin-0-a"},
	} {
		if _, _, err := runDriver(t, append([]string{"--bin-dir", bin, "--root", root}, a...)...); exitCode(err) != wire.CodeUsage {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// End to end through the agent, in process: the launcher, the programs, the
// fixtures and the stdin file really reach the directory the driver is given.
func TestStartbenchInProc(t *testing.T) {
	if testing.Short() {
		t.Skip("slow integration test")
	}
	out, err := exec.Command("go", "env", "GOROOT").Output()
	if err != nil {
		t.Skipf("no local go: %v", err)
	}
	goroot := strings.TrimSpace(string(out))
	noELF(t)
	var tick atomic.Uint64
	tr := client.InProc{Config: agent.Config{
		Base: t.TempDir(), Home: t.TempDir(),
		GoRoot:   func(string) (string, error) { return goroot, nil },
		Topology: [][]int{{0}, {1}, {2}, {3}},
		Stat: func() (map[int]agent.CPUStat, error) {
			n := tick.Add(100)
			m := map[int]agent.CPUStat{}
			for c := 0; c < 4; c++ {
				m[c] = agent.CPUStat{Total: n}
			}
			return m, nil
		},
		LoadAvg: filepath.Join(t.TempDir(), "none"),
		Sample:  time.Millisecond,
		Poll:    5 * time.Millisecond,
	}}
	d := t.TempDir() // no go.mod: startbench needs no module
	a := sbScript(t, d, "a", "echo a\n")
	b := sbScript(t, d, "b", "echo b\n")
	os.WriteFile(filepath.Join(d, "fx"), []byte("FIXTURE\n"), 0o644)
	os.WriteFile(filepath.Join(d, "in"), []byte("STDIN\n"), 0o644)
	root := NewRoot(Deps{
		Transport: func(*Options) (client.Transport, error) { return tr, nil },
		Getwd:     func() (string, error) { return d, nil },
		Getenv:    onHost,
		Version:   "v0.0.0",
		// the driver on the "host": prints what it was given, then fails with 5
		DriverPath: sbScript(t, d, "driver", `echo "driver: $1 $2 $4 $5"
ls "$3"
cat "$3/files/fx" "$3/stdin"
exit 5
`),
	})
	var so, se bytes.Buffer
	root.SetOut(&so)
	root.SetErr(&se)
	root.SetArgs([]string{"startbench", "--rounds", "3", "--warmup", "0", "--seed", "1", "--file", "fx", "--stdin", "in", "x=" + a, "y=" + b, "--aa", "x,y"})
	err = root.ExecuteContext(context.Background())
	if exitCode(err) != 5 {
		t.Fatalf("the driver's status is not the command's: %v\n%s%s", err, so.String(), se.String())
	}
	for _, w := range []string{"driver: startbench-run --bin-dir --rounds 3", "bin-0-a", "bin-1-b", "FIXTURE", "STDIN"} {
		if !strings.Contains(so.String(), w) {
			t.Errorf("missing %q in\n%s", w, so.String())
		}
	}
}
