package cli

import (
	"bytes"
	"context"
	"debug/elf"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-fleettools/offload/internal/client"
	"github.com/go-fleettools/offload/internal/wire"
)

// fakeHost answers probes, status and runs as one host of a pool would.
type fakeHost struct {
	mu        sync.Mutex
	probe     wire.Probe
	missing   bool  // the agent is not installed
	down      error // ssh cannot reach it
	installs  int
	installEr error
	stays     bool // an install changes nothing
	ops       []string
}

func (f *fakeHost) Start(context.Context) (io.WriteCloser, io.Reader, func() error, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down != nil {
		return nil, nil, nil, f.down
	}
	if f.missing {
		return nil, nil, nil, &client.TransportError{Kind: client.ErrNotInstalled, Msg: "not installed"}
	}
	cr, cw := io.Pipe()
	ar, aw := io.Pipe()
	probe := f.probe
	go func() {
		defer aw.Close()
		_ = wire.WriteJSON(aw, wire.TReady, wire.Ready{Version: wire.Version, Build: "fake"})
		typ, p, err := wire.ReadFrame(cr, 1<<24)
		if err != nil || typ != wire.THello {
			return
		}
		var h wire.Hello
		_ = wire.DecodeJSON(p, &h)
		f.mu.Lock()
		f.ops = append(f.ops, h.Op)
		f.mu.Unlock()
		switch h.Op {
		case "probe":
			_ = wire.WriteJSON(aw, wire.TExit, wire.Exit{Probe: &probe})
		case "status":
			_ = wire.WriteJSON(aw, wire.TExit, wire.Exit{Status: "load 0\n"})
		default:
			_ = wire.WriteJSON(aw, wire.TNeed, wire.Need{})
			for {
				typ, _, err := wire.ReadFrame(cr, 1<<24)
				if err != nil || typ == wire.TEnd {
					break
				}
			}
			_ = wire.WriteJSON(aw, wire.TExit, wire.Exit{})
		}
	}()
	return cw, ar, func() error { return nil }, nil
}

func (f *fakeHost) Install(context.Context, string, string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.installs++
	if f.installEr == nil && !f.stays {
		f.missing, f.probe.Go = false, true
	}
	return f.installEr
}

func (f *fakeHost) ran(op string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, o := range f.ops {
		if o == op {
			return true
		}
	}
	return false
}

func idle(load float64) *fakeHost {
	return &fakeHost{probe: wire.Probe{Load1: load, Cores: 32, Reserve: 4, Idle: 28, Free: 50 << 30, Go: true}}
}

// runPool runs the command with the pool of hosts named a, b, ... in order.
func runPool(t *testing.T, hosts map[string]*fakeHost, file string, args ...string) (string, string, error) {
	t.Helper()
	return runPoolDeps(t, hosts, file, nil, args...)
}

// runPoolDeps is runPool with change applied to the dependencies. A panic is a
// failed assertion, so that it is reported as one.
func runPoolDeps(t *testing.T, hosts map[string]*fakeHost, file string, change func(*Deps), args ...string) (stdout, stderr string, err error) {
	t.Helper()
	defer func() {
		if r := recover(); r != nil {
			t.Errorf("%q panicked: %v", args, r)
		}
	}()
	cfg := t.TempDir()
	if err := os.MkdirAll(filepath.Join(cfg, "offload"), 0o700); err != nil {
		t.Fatal(err)
	}
	if file != "" {
		if err := os.WriteFile(filepath.Join(cfg, "offload", HostsFile), []byte(file), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	dir := gitModule(t)
	var so, se bytes.Buffer
	var mu sync.Mutex
	deps := Deps{
		Transport: func(o *Options) (client.Transport, error) {
			mu.Lock()
			defer mu.Unlock()
			h, ok := hosts[o.Host]
			if o.Host == "" { // what client.SSH answers
				return &fakeHost{down: &client.Error{Code: wire.CodeUsage, Msg: "no host"}}, nil
			}
			if !ok {
				return nil, errors.New("unexpected host " + o.Host)
			}
			return h, nil
		},
		Getwd:     func() (string, error) { return dir, nil },
		Getenv:    noenv,
		Version:   "v0.0.0",
		ConfigDir: func() (string, error) { return cfg, nil },
	}
	if change != nil {
		change(&deps)
	}
	root := NewRoot(deps)
	root.SetOut(&so)
	root.SetErr(&se)
	root.SetArgs(args)
	err = root.ExecuteContext(context.Background())
	return so.String(), se.String(), err
}

const ab = "# pool\na\nb\n"

func unreachable(msg string) error {
	return &client.Error{Code: wire.CodeUnreachable, Msg: msg}
}

func TestPoolPicksTheFreeHost(t *testing.T) {
	busy, free := idle(30), idle(1)
	_, se, err := runPool(t, map[string]*fakeHost{"a": busy, "b": free}, ab, "test", "-v", "./...")
	if err != nil || !free.ran("test") || busy.ran("test") || !strings.Contains(se, "using b ") {
		t.Fatalf("%v\n%s", err, se)
	}
}

func TestPoolSkipsShortDiskAndUnreachable(t *testing.T) {
	full, down, ok := idle(0), idle(0), idle(20)
	full.probe.Free = 1 << 30
	down.down = unreachable("ssh failed")
	bin := fakeELF(t, uint16(elf.EM_X86_64), 2, 2)
	_, se, err := runPool(t, map[string]*fakeHost{"a": full, "b": down, "c": ok}, "a\nb\nc\n", "exec", "-v", "--", bin)
	if err != nil || !ok.ran("exec") || full.ran("exec") || !strings.Contains(se, "skipping b: ssh failed") {
		t.Fatalf("%v\n%s", err, se)
	}
}

func TestPoolAllUnreachable(t *testing.T) {
	a, b := idle(0), idle(0)
	a.down, b.down = unreachable("down"), unreachable("down")
	_, _, err := runPool(t, map[string]*fakeHost{"a": a, "b": b}, ab, "test")
	wantExit(t, err, wire.CodeUnreachable, "no host of the pool answered")
}

// With no host able to start it, the run still goes to one, whose agent queues
// or refuses it: the pool makes up no exit status.
func TestPoolFallbackLetsTheAgentAnswer(t *testing.T) {
	full, loaded := idle(0), idle(99)
	full.probe.Free = 1 << 30
	_, _, err := runPool(t, map[string]*fakeHost{"a": full, "b": loaded}, ab, "test")
	if err != nil || !loaded.ran("test") || full.ran("test") {
		t.Fatalf("%v", err)
	}
}

// silentHost accepts the connection and never answers.
type silentHost struct{}

func (silentHost) Start(ctx context.Context) (io.WriteCloser, io.Reader, func() error, error) {
	ar, aw := io.Pipe()
	context.AfterFunc(ctx, func() { _ = aw.Close() })
	_, cw := io.Pipe()
	return cw, ar, func() error { return nil }, nil
}

func TestPoolDoesNotWaitForTheSlowest(t *testing.T) {
	old := probeGrace
	probeGrace = 50 * time.Millisecond
	defer func() { probeGrace = old }()
	o := &Options{MaxLoad: 24, MinFreeGB: 5}
	ms := []*member{
		{host: "silent", o: *o, tr: silentHost{}},
		{host: "up", o: *o, tr: idle(0)},
	}
	start := time.Now()
	probeAll(context.Background(), ms, o, 4)
	if ms[0].err == nil || ms[1].err != nil || time.Since(start) > probeLimit/2 {
		t.Fatalf("%v, %v after %v", ms[0].err, ms[1].err, time.Since(start))
	}
}

func TestChooseDoesNotInstallBesideAnIdleHost(t *testing.T) {
	o := &Options{MaxLoad: 24, MinFreeGB: 5}
	ready := &member{host: "ready", p: &idle(0).probe}
	bare := &member{host: "bare"}
	for _, key := range []string{"k1", "k2", "k3", "k4", "k5", "k6", "k7", "k8"} {
		if h := choose([]*member{ready, bare}, o, 4, key); h != ready {
			t.Fatalf("%s went to %s", key, h.host)
		}
	}
}

// Every command the sweep refusals advise must pass the hook.
func TestSweepAdviceIsAllowed(t *testing.T) {
	for _, cmd := range []string{"mutsweep -diff origin/main", "mutsweep -diff origin/main -- go test ./..."} {
		why := Judge(cmd)
		_, rest, ok := strings.Cut(why, "`mutsweep ... ")
		advice, _, _ := strings.Cut(rest, "`")
		if !ok || advice == "" {
			t.Fatalf("no advice in %q", why)
		}
		if again := Judge("mutsweep " + advice); again != "" {
			t.Errorf("advice %q is refused: %s", advice, again)
		}
	}
}

func TestPoolInstallsOnlyThePick(t *testing.T) {
	a, b := idle(0), idle(0)
	a.missing, b.missing = true, true
	_, se, err := runPool(t, map[string]*fakeHost{"a": a, "b": b}, ab, "test")
	if err != nil || a.installs+b.installs != 1 || !strings.Contains(se, "installing the agent on") {
		t.Fatalf("%v: %d %d\n%s", err, a.installs, b.installs, se)
	}
	a, b = idle(0), idle(0)
	a.missing, b.missing = true, true
	a.installEr, b.installEr = errors.New("no"), errors.New("no")
	_, _, err = runPool(t, map[string]*fakeHost{"a": a, "b": b}, ab, "test")
	if err == nil || a.installs != 1 || b.installs != 1 {
		t.Fatalf("%v: %d %d", err, a.installs, b.installs)
	}
}

func TestPoolStatusAndSetupCoverEveryHost(t *testing.T) {
	a, b := idle(0), idle(0)
	b.down = unreachable("down")
	so, _, err := runPool(t, map[string]*fakeHost{"a": a, "b": b}, ab, "status")
	if err != nil || !strings.Contains(so, "== a ==\nload 0") || !strings.Contains(so, "== b ==\nunavailable: ") {
		t.Fatalf("%v\n%s", err, so)
	}
	a.down = unreachable("down")
	_, _, err = runPool(t, map[string]*fakeHost{"a": a, "b": b}, ab, "status")
	wantExit(t, err, wire.CodeUnreachable, "no host of the pool answered")

	a, b = idle(0), idle(0)
	b.installEr = errors.New("disk")
	so, _, err = runPool(t, map[string]*fakeHost{"a": a, "b": b}, ab, "setup")
	if err == nil || !strings.Contains(so, "installed on a") || !strings.Contains(err.Error(), "b: disk") {
		t.Fatalf("%v\n%s", err, so)
	}
}

// A host whose admission lock is held reports no held core: its low load must
// not make it the one that queues the run.
func TestChooseDoesNotQueueOnALockedHost(t *testing.T) {
	o := &Options{MaxLoad: 24, MinFreeGB: 5}
	m := func(host string, p wire.Probe) *member { return &member{host: host, p: &p} }
	locked := wire.Probe{Load1: 1, Cores: 32, Reserve: 4, Free: 50 << 30, Go: true, Locked: true}
	queued := wire.Probe{Load1: 20, Cores: 32, Reserve: 4, Held: 28, Free: 50 << 30, Go: true}
	for _, ms := range [][]*member{
		{m("locked", locked), m("queued", queued)},
		{m("queued", queued), m("locked", locked)},
	} {
		if h := choose(ms, o, 4, "k").host; h != "queued" {
			t.Errorf("queued on %s", h)
		}
	}
	// a locked host still beats one short of disk, which would refuse
	full := queued
	full.Free = 1 << 30
	if h := choose([]*member{m("full", full), m("locked", locked)}, o, 4, "k").host; h != "locked" {
		t.Errorf("queued on %s", h)
	}
}

// slowInstall is a host whose install outlasts the status limit.
type slowInstall struct {
	*fakeHost
	cut bool
}

func (s *slowInstall) Install(ctx context.Context, v, b string) error {
	select {
	case <-ctx.Done():
		s.cut = true
		return ctx.Err()
	case <-time.After(4 * statusLimit):
	}
	return s.fakeHost.Install(ctx, v, b)
}

func TestPoolStatusLimitLeavesTheInstallAlone(t *testing.T) {
	old := statusLimit
	statusLimit = 500 * time.Millisecond
	defer func() { statusLimit = old }()
	a := &slowInstall{fakeHost: idle(0)}
	a.missing = true
	so, _, err := runPoolDeps(t, nil, "a\n", func(d *Deps) {
		d.Transport = func(*Options) (client.Transport, error) { return a, nil }
	}, "status")
	if err != nil || a.cut || !strings.Contains(so, "load 0") {
		t.Fatalf("%v, install cut: %t\n%s", err, a.cut, so)
	}
}

func TestPoolRefusesWhatNeedsOneHost(t *testing.T) {
	a := idle(0)
	hosts := map[string]*fakeHost{"a": a}
	for _, args := range [][]string{
		{"test", "--avoid", "1"},
		{"test", "--host", ""},
		{"status", "--host", ""},
		{"startbench", "--pmu-sudo", "x=/nonexistent", "y=/nonexistent"},
	} {
		if _, _, err := runPool(t, hosts, "a\n", args...); exitCode(err) != wire.CodeUsage {
			t.Errorf("%v: %v", args, err)
		}
	}
	if len(a.ops) != 0 {
		t.Errorf("a refused command reached the host: %v", a.ops)
	}
}

func TestPoolFile(t *testing.T) {
	for name, file := range map[string]string{
		"only comments": "# none\n",
		"option":        "-oProxyCommand=true\n",
		"two words":     "a b\n",
		"too many":      strings.Repeat("h", 1) + "\nh1\nh2\nh3\nh4\nh5\nh6\nh7\nh8\nh9\nh10\nh11\nh12\nh13\nh14\nh15\nh16\nh17\nh18\nh19\nh20\nh21\nh22\nh23\nh24\nh25\nh26\nh27\nh28\nh29\nh30\nh31\nh32\n",
		"too large":     strings.Repeat("#", maxHostsBytes+1),
	} {
		if _, _, err := runPool(t, nil, file, "status"); exitCode(err) != wire.CodeUsage {
			t.Errorf("%s: %v", name, err)
		}
	}
	// no file: the compiled-in pool
	cfg := t.TempDir()
	got, err := poolHosts(Deps{ConfigDir: func() (string, error) { return cfg, nil }})
	if err != nil || len(got) != len(DefaultHosts) {
		t.Fatalf("%v %v", got, err)
	}
	for _, h := range got {
		if h == "fractal" || !client.ValidHost(h) {
			t.Errorf("default pool has %q", h)
		}
	}
	if !slices.Contains(got, "offload-ccdps-7") {
		t.Errorf("default pool lacks offload-ccdps-7: %v", got)
	}
	// a directory in its place is an error, not the default
	if err := os.MkdirAll(filepath.Join(cfg, "offload", HostsFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := poolHosts(Deps{ConfigDir: func() (string, error) { return cfg, nil }}); err == nil {
		t.Error("a directory was accepted as the hosts file")
	}
}

func TestChoose(t *testing.T) {
	m := func(host string, p wire.Probe) *member { return &member{host: host, p: &p} }
	o := &Options{MaxLoad: 24, MinFreeGB: 5}
	base := wire.Probe{Cores: 32, Reserve: 4, Idle: 28, Free: 50 << 30, Go: true}
	a, b := m("a", base), m("b", base)
	// the same key goes to the same host, different keys spread
	seen := map[string]bool{}
	for _, key := range []string{"k1", "k2", "k3", "k4", "k5", "k6", "k7", "k8"} {
		h := choose([]*member{a, b}, o, 4, key).host
		if h != choose([]*member{b, a}, o, 4, key).host {
			t.Fatalf("%s: order changed the pick", key)
		}
		seen[h] = true
	}
	if len(seen) != 2 {
		t.Errorf("every key picked %v", seen)
	}
	// too big for one, fits the other
	small := base
	small.Cores, small.Idle = 16, 12
	if h := choose([]*member{m("small", small), m("big", base)}, o, 20, "k").host; h != "big" {
		t.Errorf("20 cores went to %s", h)
	}
	// none starts it at once: the one that can queue it, not the one too small
	held := base
	held.Held, held.Idle = 28, 0
	if h := choose([]*member{m("small", small), m("held", held)}, o, 20, "k").host; h != "held" {
		t.Errorf("queued on %s", h)
	}
	// all short of disk: the one with most room
	x, y := base, base
	x.Free, y.Free = 1<<30, 2<<30
	if h := choose([]*member{m("x", x), m("y", y)}, o, 4, "k").host; h != "y" {
		t.Errorf("short of disk: %s", h)
	}
}
