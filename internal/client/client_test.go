// Not built on windows: these tests fake ssh and the agent with POSIX shell
// scripts and file modes, and the agent they drive is a stub on windows.

//go:build !windows

package client

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-fleettools/offload/internal/agent"
	"github.com/go-fleettools/offload/internal/wire"
)

var sharedBase string

func TestMain(m *testing.M) {
	d, err := os.MkdirTemp("", "offload-client-test-")
	if err != nil {
		panic(err)
	}
	sharedBase = d
	code := m.Run()
	// The Go build cache marks nothing read-only, but be safe.
	_ = exec.Command("chmod", "-R", "u+w", d).Run()
	_ = os.RemoveAll(d)
	os.Exit(code)
}

func localGoRoot(t *testing.T) (root, version string) {
	t.Helper()
	out, err := exec.Command("go", "env", "GOROOT", "GOVERSION").Output()
	if err != nil {
		t.Skipf("no local go: %v", err)
	}
	f := strings.Fields(string(out))
	if len(f) != 2 {
		t.Skipf("go env: %q", out)
	}
	return f[0], strings.TrimPrefix(f[1], "go")
}

// inprocSlow is inproc for the tests that run a real go toolchain or sleep:
// `go test -short` skips them, so a mutation sweep runs the guard tests only.
func inprocSlow(t *testing.T) (InProc, string) {
	t.Helper()
	if testing.Short() {
		t.Skip("slow integration test")
	}
	return inproc(t)
}

func inproc(t *testing.T) (InProc, string) {
	t.Helper()
	root, ver := localGoRoot(t)
	var tick atomic.Uint64
	cfg := agent.Config{
		Base:     sharedBase,
		Home:     t.TempDir(),
		GoRoot:   func(string) (string, error) { return root, nil },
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
	}
	return InProc{Config: cfg}, ver
}

func module(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	if err := exec.Command("git", "-C", root, "init", "-q").Run(); err != nil {
		t.Fatal(err)
	}
	for rel, body := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func req(op, dir, ver string, args ...string) (Request, *bytes.Buffer, *bytes.Buffer) {
	var so, se bytes.Buffer
	return Request{Op: op, Args: args, Dir: dir, Go: ver, Cores: 1, WaitSec: 30, MaxOutput: 1 << 20, Stdout: &so, Stderr: &se}, &so, &se
}

const goMod = "module example.com/m\n\ngo 1.21\n"

func TestRunTestPassAndFail(t *testing.T) {
	tr, ver := inprocSlow(t)
	dir := module(t, map[string]string{
		"go.mod":         goMod,
		"a.go":           "package m\nfunc One() int { return 1 }\n",
		"a_test.go":      "package m\nimport (\"os\";\"testing\")\nfunc TestOne(t *testing.T) { if One() != 1 { t.Fatal() }\n b, err := os.ReadFile(\"testdata/x.txt\"); if err != nil || string(b) != \"hi\" { t.Fatal(\"testdata\", err) } }\n",
		"testdata/x.txt": "hi",
	})
	r, so, se := req("test", dir, ver, "-count=1", "./...")
	res, err := Run(context.Background(), tr, r)
	if err != nil || res.Code != 0 {
		t.Fatalf("pass: %v %+v\n%s\n%s", err, res, so, se)
	}
	if !strings.Contains(so.String(), "ok") {
		t.Errorf("stdout not streamed: %q", so)
	}

	if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte("package m\nfunc One() int { return 2 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r, so, _ = req("test", dir, ver, "-count=1", "./...")
	res, err = Run(context.Background(), tr, r)
	if err != nil {
		t.Fatal(err)
	}
	if res.Code != 1 || !strings.Contains(so.String(), "FAIL") {
		t.Errorf("a failing test must return go's status 1: %+v\n%s", res, so)
	}
}

func TestRunFromSubdirectory(t *testing.T) {
	tr, ver := inprocSlow(t)
	dir := module(t, map[string]string{
		"go.mod":          goMod,
		"sub/s.go":        "package sub\n",
		"sub/s_test.go":   "package sub\nimport \"testing\"\nfunc TestS(t *testing.T) {}\n",
		"other/o_test.go": "package other\nimport \"testing\"\nfunc TestO(t *testing.T) { t.Fatal() }\n",
	})
	r, so, _ := req("test", filepath.Join(dir, "sub"), ver, "-count=1", ".")
	res, err := Run(context.Background(), tr, r)
	if err != nil || res.Code != 0 {
		t.Fatalf("%v %+v\n%s", err, res, so)
	}
}

func TestRunBuildOut(t *testing.T) {
	tr, ver := inprocSlow(t)
	dir := module(t, map[string]string{
		"go.mod":  goMod,
		"main.go": "package main\nfunc main() { println(\"hi\") }\n",
	})
	target := filepath.Join(t.TempDir(), "bin", "prog")
	r, _, se := req("build", dir, ver, ".")
	r.BuildOut = target
	res, err := Run(context.Background(), tr, r)
	if err != nil || res.Code != 0 {
		t.Fatalf("%v %+v\n%s", err, res, se)
	}
	fi, err := os.Stat(target)
	if err != nil || fi.Mode()&0o100 == 0 {
		t.Fatalf("binary not delivered: %v %v", fi, err)
	}
	entries, _ := os.ReadDir(filepath.Dir(target))
	if len(entries) != 1 {
		t.Errorf("temp files left beside the target: %v", entries)
	}
	// A build with no main package and -o must not claim success silently.
	dir2 := module(t, map[string]string{"go.mod": goMod, "l.go": "package l\n"})
	r, _, _ = req("build", dir2, ver, ".")
	r.BuildOut = filepath.Join(t.TempDir(), "x")
	res, err = Run(context.Background(), tr, r)
	if err == nil && res != nil && res.Code == 0 {
		t.Error("a build that produced no binary reported success")
	}
}

func TestRunFuzzReturnsCorpus(t *testing.T) {
	tr, ver := inprocSlow(t)
	dir := module(t, map[string]string{
		"go.mod":    goMod,
		"f.go":      "package m\nfunc Boom(s string) { if s == \"\\x00boom\" { panic(\"x\") } }\n",
		"f_test.go": "package m\nimport \"testing\"\nfunc FuzzBoom(f *testing.F) { f.Add(\"a\"); f.Fuzz(func(t *testing.T, s string) { if len(s) > 0 && s[0] == 'Z' { t.Fatal(\"found\") } }) }\n",
	})
	r, so, se := req("fuzz", dir, ver, "-run=^$", "-fuzz=FuzzBoom", "-fuzztime=20s", ".")
	// Bounded: the first fuzz run of a toolchain builds an instrumented standard
	// library into an empty build cache (about 12 s here, minutes on a loaded or
	// slow machine), and without a bound a stuck run hangs the whole suite.
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	res, err := Run(ctx, tr, r)
	if err != nil {
		t.Fatalf("%v\n%s%s", err, so, se)
	}
	if res.Code == 0 {
		t.Skipf("the fuzzer did not find the planted failure in time:\n%s%s", so, se)
	}
	ents, _ := filepath.Glob(filepath.Join(dir, "testdata", "fuzz", "FuzzBoom", "*"))
	if len(ents) == 0 {
		t.Fatalf("the failing input was not brought back:\n%s%s", so, se)
	}
}

func TestRunExec(t *testing.T) {
	tr, ver := inprocSlow(t)
	dir := module(t, map[string]string{"go.mod": goMod})
	bin := filepath.Join(t.TempDir(), "x.test")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho \"args: $*\"\nexit 3\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	r, so, _ := req("exec", dir, ver, "-test.v", "a b")
	r.Binary = &Extra{Name: "x.test", Abs: bin}
	res, err := Run(context.Background(), tr, r)
	if err != nil {
		t.Fatal(err)
	}
	if res.Code != 3 || !strings.Contains(so.String(), "args: -test.v a b") {
		t.Errorf("%+v %q", res, so)
	}
}

func TestRunOutputLimit(t *testing.T) {
	tr, ver := inprocSlow(t)
	dir := module(t, map[string]string{"go.mod": goMod})
	bin := filepath.Join(t.TempDir(), "spam")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nwhile :; do echo aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa; done\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	r, so, _ := req("exec", dir, ver)
	r.MaxOutput = 64 << 10
	r.Binary = &Extra{Name: "spam", Abs: bin}
	start := time.Now()
	// A bound: without the agent's limit the script never ends, and a test
	// that waits for it would hang instead of failing.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	res, err := Run(ctx, tr, r)
	if ctx.Err() != nil {
		t.Fatalf("the run was not stopped by the output limit: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	if res.Code != wire.CodeOutput {
		t.Errorf("code %d, want %d", res.Code, wire.CodeOutput)
	}
	if so.Len() > 64<<10+(1<<20) {
		t.Errorf("%d bytes arrived despite the limit", so.Len())
	}
	if time.Since(start) > 30*time.Second {
		t.Error("the run was not stopped")
	}
}

func TestRunCancelStopsTheRun(t *testing.T) {
	tr, ver := inprocSlow(t)
	dir := module(t, map[string]string{"go.mod": goMod})
	bin := filepath.Join(t.TempDir(), "sleeper")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nsleep 300\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(1500 * time.Millisecond); cancel() }()
	r, _, _ := req("exec", dir, ver)
	r.Binary = &Extra{Name: "sleeper", Abs: bin}
	start := time.Now()
	_, _ = Run(ctx, tr, r)
	if time.Since(start) > 60*time.Second {
		t.Fatal("cancellation did not stop the remote run")
	}
}

func TestRunRefusals(t *testing.T) {
	tr, ver := inproc(t)
	dir := module(t, map[string]string{"go.mod": goMod, "a_test.go": "package m\n"})
	r, _, _ := req("test", dir, "9.99.99", ".")
	tr.Config.GoRoot = func(v string) (string, error) { return "", errors.New("toolchain go" + v + " is not installed") }
	_, err := Run(context.Background(), tr, r)
	var ce *Error
	if !errors.As(err, &ce) || ce.Code != wire.CodeRefused || !strings.Contains(ce.Msg, "not installed") {
		t.Errorf("missing toolchain: %v", err)
	}
	r, _, _ = req("test", dir, ver, ".")
	r.Env = map[string]string{"GOPROXY": "http://evil"}
	_, err = Run(context.Background(), tr, r)
	if !errors.As(err, &ce) || ce.Code != wire.CodeRefused {
		t.Errorf("forbidden env: %v", err)
	}
	r, _, _ = req("test", t.TempDir(), ver, ".")
	_, err = Run(context.Background(), tr, r)
	if !errors.As(err, &ce) || ce.Code != wire.CodeUsage {
		t.Errorf("outside a module: %v", err)
	}
}

func TestStatus(t *testing.T) {
	tr, _ := inproc(t)
	r, so, _ := req("status", "", "1.27.4")
	res, err := Run(context.Background(), tr, r)
	if err != nil || res.Code != 0 || !strings.Contains(so.String(), "physical cores") {
		t.Fatalf("%v %+v %q", err, res, so)
	}
}

func TestRunBusyIsRefusedNotQueuedForever(t *testing.T) {
	tr, ver := inprocSlow(t)
	dir := module(t, map[string]string{"go.mod": goMod, "a_test.go": "package m\n"})
	r, _, _ := req("test", dir, ver, ".")
	r.Cores = 4
	r.WaitSec = 0
	tr.Config.Reserve = 0
	// Hold every core with a first request that sleeps.
	bin := filepath.Join(t.TempDir(), "sleeper")
	_ = os.WriteFile(bin, []byte("#!/bin/sh\nsleep 20\n"), 0o755)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	first, _, _ := req("exec", dir, ver)
	first.Cores = 4
	first.Binary = &Extra{Name: "sleeper", Abs: bin}
	go func() { _, _ = Run(ctx, tr, first) }()
	time.Sleep(3 * time.Second)
	_, err := Run(context.Background(), tr, r)
	var ce *Error
	if !errors.As(err, &ce) || ce.Code != wire.CodeBusy {
		t.Errorf("want busy (73), got %v", err)
	}
}

func fakeSSH(t *testing.T, script string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "ssh")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestSSHClassifiesFailures(t *testing.T) {
	cases := []struct {
		name, script string
		code         int
		notInstalled bool
	}{
		{"unreachable", "echo 'ssh: connect to host x port 22: Connection refused' >&2; exit 255", wire.CodeUnreachable, false},
		{"not installed", "echo 'sh: 1: exec: not found' >&2; exit 127", wire.CodeUnreachable, true},
		{"dies silently", "exit 0", wire.CodeUnreachable, false},
	}
	dir := module(t, map[string]string{"go.mod": goMod})
	for _, c := range cases {
		s := &SSH{Host: "h", Agent: "v0.1.0", Command: fakeSSH(t, c.script)}
		r, _, _ := req("test", dir, "1.27.4", ".")
		_, err := Run(context.Background(), s, r)
		if err == nil {
			t.Errorf("%s: no error", c.name)
			continue
		}
		var te *TransportError
		if c.notInstalled != errors.As(err, &te) {
			t.Errorf("%s: not-installed classification wrong: %v", c.name, err)
		}
		var ce *Error
		if !c.notInstalled && (!errors.As(err, &ce) || ce.Code != c.code) {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}

func TestSSHArgvNeverCarriesUserData(t *testing.T) {
	log := filepath.Join(t.TempDir(), "argv")
	s := &SSH{Host: "fractal", Agent: "v0.1.0", Command: fakeSSH(t, "printf '%s\\n' \"$@\" > "+log+"; exit 255")}
	dir := module(t, map[string]string{"go.mod": goMod})
	r, _, _ := req("test", dir, "1.27.4", "-run", "$(touch /tmp/pwned); `id`", "./...")
	r.Env = map[string]string{"GOEXPERIMENT": "x;y"}
	_, _ = Run(context.Background(), s, r)
	b, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	argv := string(b)
	for _, bad := range []string{"touch", "pwned", "id`", "GOEXPERIMENT", "./...", dir} {
		if strings.Contains(argv, bad) {
			t.Errorf("user data %q reached the ssh command line:\n%s", bad, argv)
		}
	}
	for _, want := range []string{"BatchMode=yes", "ForwardAgent=no", "--\nfractal\n", ".cache/offload/bin/v0.1.0/offload\" agent"} {
		if !strings.Contains(argv, want) {
			t.Errorf("missing %q in\n%s", want, argv)
		}
	}
}

func TestSSHRefusesStrangeHostAndVersion(t *testing.T) {
	for _, h := range []string{"-oProxyCommand=x", "a b", "a;b", "", "$(x)", "a\nb"} {
		if _, _, _, err := (&SSH{Host: h, Agent: "v0.1.0"}).Start(context.Background()); err == nil {
			t.Errorf("host %q accepted", h)
		}
	}
	for _, v := range []string{"../x", "v1; rm", "", "-x", "a/b", "a b"} {
		if _, _, _, err := (&SSH{Host: "h", Agent: v}).Start(context.Background()); err == nil {
			t.Errorf("agent %q accepted", v)
		}
	}
	if err := (&SSH{Host: "h", Agent: "v0.1.0"}).Install(context.Background(), "1.27.4; id", ""); err == nil {
		t.Error("go version with shell syntax accepted")
	}
}

func TestDevAgentName(t *testing.T) {
	p := filepath.Join(t.TempDir(), "b")
	_ = os.WriteFile(p, []byte("x"), 0o755)
	n, err := DevAgentName(p)
	if err != nil || !strings.HasPrefix(n, "dev-") || len(n) != 16 {
		t.Errorf("%q %v", n, err)
	}
}

// TestFractal runs against the real host when it is reachable. It needs a
// linux/amd64 agent build, made here.
func TestFractal(t *testing.T) {
	if testing.Short() {
		t.Skip("short")
	}
	host := os.Getenv("OFFLOAD_TEST_HOST")
	if host == "" {
		host = "fractal"
	}
	if err := exec.Command("ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=5", "--", host, "true").Run(); err != nil {
		t.Skipf("%s unreachable: %v", host, err)
	}
	bin := filepath.Join(t.TempDir(), "offload")
	build := exec.Command("go", "build", "-o", bin, "github.com/go-fleettools/offload/cmd/offload")
	build.Env = append(os.Environ(), "GOOS=linux", "GOARCH=amd64", "CGO_ENABLED=0")
	build.Dir = "."
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("building the linux agent: %v\n%s", err, out)
	}
	name, err := DevAgentName(bin)
	if err != nil {
		t.Fatal(err)
	}
	s := &SSH{Host: host, Agent: name}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if err := s.Install(ctx, "1.27.4", bin); err != nil {
		t.Fatal(err)
	}
	dir := module(t, map[string]string{
		"go.mod":    goMod,
		"a.go":      "package m\nfunc One() int { return 1 }\n",
		"a_test.go": "package m\nimport \"testing\"\nfunc TestOne(t *testing.T) { if One() != 1 { t.Fatal() } }\n",
	})
	r, so, se := req("test", dir, "1.27.4", "-count=1", "./...")
	r.Verbose = true
	res, err := Run(ctx, s, r)
	if err != nil || res.Code != 0 {
		t.Fatalf("%v %+v\n%s\n%s", err, res, so, se)
	}
	if len(res.Exit.Cores) == 0 {
		t.Error("no pinning reported")
	}
}

// A free-space check that cannot read the filesystem must not refuse a run,
// and its one-line note must reach the caller's stderr: the note is sent after
// the upload, because the client reads only a refusal, an exit or the upload
// request before it (a note sent first made the run fail with exit 75).
func TestRunWarnsWhenFreeSpaceIsUnreadable(t *testing.T) {
	tr, ver := inprocSlow(t)
	tr.Config.Free = func(string) (uint64, error) { return 0, errors.New("statfs boom") }
	dir := module(t, map[string]string{
		"go.mod":    goMod,
		"a.go":      "package m\n",
		"a_test.go": "package m\nimport \"testing\"\nfunc TestA(t *testing.T) {}\n",
	})
	r, so, se := req("test", dir, ver, "-count=1", "./...")
	res, err := Run(context.Background(), tr, r)
	if err != nil || res.Code != 0 {
		t.Fatalf("an unreadable filesystem must not refuse the run: %v %+v\n%s\n%s", err, res, so, se)
	}
	for _, want := range []string{"free-disk check skipped", "statfs boom"} {
		if !strings.Contains(se.String(), want) {
			t.Errorf("stderr lacks %q: %q", want, se)
		}
	}
}
