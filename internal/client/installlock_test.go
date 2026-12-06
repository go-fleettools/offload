//go:build !windows

package client

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// flockSource is a real flock(1) for the tests (macOS has none, and BusyBox's
// has no -w): flock -w SEC FD|FILE [CMD...] takes LOCK_EX with syscall.Flock,
// polling until the deadline, then runs CMD. It is the kernel's lock, the one the
// agent's tryLock takes.
const flockSource = `package main

import (
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"time"
)

func main() {
	a := os.Args[1:]
	if len(a) < 3 || a[0] != "-w" {
		os.Stderr.WriteString("flock: usage: flock -w SEC FD|FILE [CMD...]\n")
		os.Exit(64)
	}
	sec, err := strconv.ParseFloat(a[1], 64)
	if err != nil {
		os.Exit(64)
	}
	deadline := time.Now().Add(time.Duration(sec * float64(time.Second)))
	var fd int
	if n, err := strconv.Atoi(a[2]); err == nil {
		fd = n
	} else {
		f, err := os.Open(a[2])
		if err != nil {
			os.Exit(1)
		}
		fd = int(f.Fd())
	}
	for {
		err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if err != syscall.EWOULDBLOCK || time.Now().After(deadline) {
			os.Exit(1)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if len(a) > 3 {
		c := exec.Command(a[3], a[4:]...)
		c.Stdout, c.Stderr = os.Stdout, os.Stderr
		if err := c.Run(); err != nil {
			os.Exit(1)
		}
	}
}
`

// buildFlock compiles flockSource into a directory and returns it.
func buildFlock(t *testing.T) string {
	t.Helper()
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "main.go"), []byte(flockSource), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "go.mod"), []byte("module flock\n\ngo 1.21\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	cmd := exec.Command("go", "build", "-o", filepath.Join(bin, "flock"), ".")
	cmd.Dir = src
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("building the test flock: %v: %s", err, out)
	}
	return bin
}

// env is one installLock run: a fresh HOME-less offload directory B and a PATH
// whose front holds the real flock and any fake programs.
type env struct {
	t   *testing.T
	bin string
	b   string
	l   string
	lf  string
}

func newEnv(t *testing.T, fakes map[string]string) *env {
	t.Helper()
	e := &env{t: t, bin: buildFlock(t), b: filepath.Join(t.TempDir(), "offload")}
	if err := os.MkdirAll(e.b, 0o755); err != nil {
		t.Fatal(err)
	}
	e.l = filepath.Join(e.b, "locks")
	e.lf = filepath.Join(e.l, "install.lock")
	for name, body := range fakes {
		e.fake(name, body)
	}
	return e
}

// fake writes (or replaces) a program in the front of PATH.
func (e *env) fake(name, body string) {
	e.t.Helper()
	if err := os.WriteFile(filepath.Join(e.bin, name), []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		e.t.Fatal(err)
	}
}

// script is the installLock prefix as run by `set -e` sh, then tail.
func (e *env) script(tail string) string {
	return "set -e; umask 022; B=" + e.b + "; " + installLock + tail
}

// run runs the script with a deadline (a refusal that blocked on a FIFO is a
// failure, not a hang) and returns stderr and the error. The tail command
// writes a marker: it must have run exactly when the script succeeded.
func (e *env) run(tail string) (stderr string, err error) {
	e.t.Helper()
	marker := filepath.Join(e.t.TempDir(), "ran")
	cmd := e.command(context.Background(), e.script(tail+"touch "+marker))
	var se strings.Builder
	cmd.Stderr = &se
	done := make(chan error, 1)
	if err := cmd.Start(); err != nil {
		e.t.Fatal(err)
	}
	go func() { done <- cmd.Wait() }()
	select {
	case err = <-done:
	case <-time.After(20 * time.Second):
		_ = cmd.Process.Kill()
		e.t.Fatalf("the script did not finish in 20 s (blocked on the lock file?): %s", se.String())
	}
	_, serr := os.Stat(marker)
	if (serr == nil) != (err == nil) {
		e.t.Errorf("later command ran=%v but script err=%v", serr == nil, err)
	}
	return se.String(), err
}

func (e *env) command(ctx context.Context, script string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "sh", "-c", script)
	cmd.Env = append(os.Environ(), "PATH="+e.bin+":"+os.Getenv("PATH"))
	return cmd
}

// lockDir creates the locks directory with the mode.
func (e *env) lockDir(mode os.FileMode) {
	e.t.Helper()
	if err := os.MkdirAll(e.l, 0o755); err != nil {
		e.t.Fatal(err)
	}
	if err := os.Chmod(e.l, mode); err != nil {
		e.t.Fatal(err)
	}
}

func names(t *testing.T, dir string) []string {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var n []string
	for _, e := range ents {
		n = append(n, e.Name())
	}
	return n
}

func TestInstallLockCreatesWhatIsAbsentNarrow(t *testing.T) {
	e := newEnv(t, nil)
	if se, err := e.run(""); err != nil {
		t.Fatalf("%v: %s", err, se)
	}
	for p, want := range map[string]os.FileMode{e.l: 0o700, e.lf: 0o600} {
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != want {
			t.Errorf("%s is %v, want %v (the script runs under umask 022)", p, fi.Mode().Perm(), want)
		}
	}
}

// A healthy lock file is kept as it is: same inode, same content (noclobber:
// removing set -C truncates it), same mode.
func TestInstallLockKeepsAHealthyLockFile(t *testing.T) {
	e := newEnv(t, nil)
	e.lockDir(0o700)
	if err := os.WriteFile(e.lf, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	before, _ := os.Lstat(e.lf)
	if se, err := e.run(""); err != nil {
		t.Fatalf("%v: %s", err, se)
	}
	after, err := os.Lstat(e.lf)
	if err != nil || !os.SameFile(before, after) || after.Size() != 4 || after.Mode().Perm() != 0o600 {
		t.Errorf("the lock file was replaced, truncated or chmod'ed: %v %v", after, err)
	}
}

func TestInstallLockTimeoutIsAnExplicitFailure(t *testing.T) {
	// the -w 1 probe passes, the real wait times out
	e := newEnv(t, map[string]string{"flock": "case \"$*\" in \"-w 600 9\") exit 1;; esac\nexit 0\n"})
	se, err := e.run("")
	if err == nil {
		t.Fatal("a flock that times out must fail the script")
	}
	if !strings.Contains(se, "could not take the agent's install lock") {
		t.Errorf("no explicit message on stderr: %q", se)
	}
}

// A flock(1) without -w (BusyBox) is refused with its own message, not with a
// wrong "600 seconds".
func TestInstallLockRefusesAFlockWithoutW(t *testing.T) {
	e := newEnv(t, map[string]string{"flock": "echo 'flock: unrecognized option: w' >&2\nexit 1\n"})
	se, err := e.run("")
	if err == nil {
		t.Fatal("the script went on with a flock that has no -w")
	}
	if !strings.Contains(se, "must support -w") || strings.Contains(se, "600 seconds") {
		t.Errorf("wrong message: %q", se)
	}
}

func TestInstallLockRefusesWithoutFlock(t *testing.T) {
	e := newEnv(t, nil)
	if err := os.Remove(filepath.Join(e.bin, "flock")); err != nil {
		t.Fatal(err)
	}
	// a PATH with only sh's own tools: no flock anywhere
	cmd := exec.Command("sh", "-c", "set -e; B="+e.b+"; "+installLock+"touch "+filepath.Join(e.b, "ran"))
	cmd.Env = append(os.Environ(), "PATH="+e.bin+":"+toolsOnly(t))
	var se strings.Builder
	cmd.Stderr = &se
	if err := cmd.Run(); err == nil || !strings.Contains(se.String(), "flock(1) is needed") {
		t.Errorf("err=%v stderr=%q", err, se.String())
	}
	if _, err := os.Stat(filepath.Join(e.b, "ran")); err == nil {
		t.Error("the install ran without flock")
	}
}

// toolsOnly returns a directory holding links to the tools the script needs
// except flock, so PATH can be cut down to it.
func toolsOnly(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	for _, n := range []string{"id", "find", "mkdir", "touch", "true"} {
		p, err := exec.LookPath(n)
		if err != nil {
			t.Skip(err)
		}
		if err := os.Symlink(p, filepath.Join(d, n)); err != nil {
			t.Fatal(err)
		}
	}
	return d
}

// Every shape that is not a plain lock refuses the install under set -e, on a
// real flock, and nothing is renamed, truncated, chmod'ed, removed or created
// (not the lock, not what a link leads to, not the directory).
func TestInstallLockRefusesEveryBadShape(t *testing.T) {
	type shape struct {
		name  string
		setup func(e *env, victim string)
		fakes map[string]string
		check string // part of the message on stderr
	}
	shapes := []shape{
		{name: "symlink to a file", setup: func(e *env, victim string) { e.lockDir(0o700); mustSymlink(t, victim, e.lf) }},
		{name: "symlink to a directory", setup: func(e *env, victim string) {
			e.lockDir(0o700)
			d := filepath.Join(filepath.Dir(victim), "vdir")
			if err := os.Mkdir(d, 0o700); err != nil {
				t.Fatal(err)
			}
			mustSymlink(t, d, e.lf)
		}},
		{name: "dangling symlink", setup: func(e *env, victim string) {
			e.lockDir(0o700)
			mustSymlink(t, victim+".nowhere", e.lf)
		}},
		{name: "hard link", setup: func(e *env, victim string) {
			e.lockDir(0o700)
			if err := os.Link(victim, e.lf); err != nil {
				t.Skip(err)
			}
		}},
		{name: "FIFO", setup: func(e *env, victim string) {
			e.lockDir(0o700)
			if err := mkfifo(e.lf); err != nil {
				t.Skip(err)
			}
		}},
		{name: "directory", setup: func(e *env, victim string) {
			e.lockDir(0o700)
			if err := os.Mkdir(e.lf, 0o700); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "locks directory mode 0755", setup: func(e *env, victim string) { e.lockDir(0o755) }, check: "mode 0700"},
		{name: "locks directory mode 0770", setup: func(e *env, victim string) { e.lockDir(0o770) }, check: "mode 0700"},
		{name: "locks directory is a symlink", setup: func(e *env, victim string) {
			d := filepath.Join(filepath.Dir(victim), "realdir")
			if err := os.Mkdir(d, 0o700); err != nil {
				t.Fatal(err)
			}
			mustSymlink(t, d, e.l)
		}, check: "mode 0700"},
		{name: "locks directory is a file", setup: func(e *env, victim string) {
			if err := os.WriteFile(e.l, nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "another owner", setup: func(e *env, victim string) {
			e.lockDir(0o700)
			if err := os.WriteFile(e.lf, nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}, fakes: map[string]string{"id": "echo 4242424\n"}, check: "owned by you"},
	}
	for _, s := range shapes {
		t.Run(s.name, func(t *testing.T) {
			e := newEnv(t, s.fakes)
			victim := filepath.Join(t.TempDir(), "victim")
			if err := os.WriteFile(victim, []byte("keep"), 0o644); err != nil {
				t.Fatal(err)
			}
			s.setup(e, victim)
			beforeL, _ := os.Lstat(e.l)
			beforeF, _ := os.Lstat(e.lf)
			var ents []string
			if beforeL != nil && beforeL.IsDir() {
				ents = names(t, e.l)
			}
			se, err := e.run("")
			if err == nil {
				t.Fatalf("the install went on over a bad lock: %s", se)
			}
			if !strings.Contains(se, e.l) {
				t.Errorf("the message does not name the path: %q", se)
			}
			if !strings.Contains(se, "by hand") {
				t.Errorf("the message does not say to remove it by hand: %q", se)
			}
			if s.check != "" && !strings.Contains(se, s.check) {
				t.Errorf("message %q lacks %q", se, s.check)
			}
			afterL, _ := os.Lstat(e.l)
			afterF, _ := os.Lstat(e.lf)
			if !sameLstat(beforeL, afterL) || !sameLstat(beforeF, afterF) {
				t.Errorf("a path was replaced, removed or created: %v/%v -> %v/%v", beforeL, beforeF, afterL, afterF)
			}
			if beforeL != nil && afterL != nil && beforeL.Mode() != afterL.Mode() {
				t.Errorf("the locks directory was chmod'ed: %v -> %v", beforeL.Mode(), afterL.Mode())
			}
			if beforeF != nil && afterF != nil && beforeF.Mode() != afterF.Mode() {
				t.Errorf("the lock was chmod'ed: %v -> %v", beforeF.Mode(), afterF.Mode())
			}
			if ents != nil && !slices.Equal(ents, names(t, e.l)) {
				t.Errorf("the locks directory changed: %v -> %v", ents, names(t, e.l))
			}
			if fi, err := os.Stat(victim); err != nil || fi.Size() != 4 || fi.Mode().Perm() != 0o644 {
				t.Errorf("the victim was touched: %v %v", fi, err)
			}
			if _, err := os.Lstat(victim + ".nowhere"); err == nil {
				t.Error("a dangling symlink was written through")
			}
		})
	}
}

func sameLstat(a, b os.FileInfo) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return os.SameFile(a, b)
}

func mustSymlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Skip(err)
	}
}

// A find that is missing (127) or rejects its predicates (1), an id that fails,
// or a mkdir that fails refuses the install with its own message: what cannot be
// judged is not accepted.
func TestInstallLockRefusesWhenAToolFails(t *testing.T) {
	for _, c := range []struct{ prog, status, msg string }{
		{"find", "1", "find(1)"}, {"find", "127", "find(1)"},
		{"id", "1", "id(1) failed"},
		{"mkdir", "1", "could not create"},
	} {
		e := newEnv(t, map[string]string{c.prog: "exit " + c.status + "\n"})
		se, err := e.run("")
		if err == nil || !strings.Contains(se, c.msg) {
			t.Errorf("%s exit %s: err=%v stderr=%q, want a refusal naming %q", c.prog, c.status, err, se, c.msg)
		}
	}
	// the find of the lock FILE fails while the directory's passes
	realFind, err := exec.LookPath("find")
	if err != nil {
		t.Skip(err)
	}
	e := newEnv(t, map[string]string{"find": "case \"$*\" in *install.lock*) exit 1;; esac\nexec " + realFind + " \"$@\"\n"})
	e.lockDir(0o700)
	if err := os.WriteFile(e.lf, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	se, err := e.run("")
	if err == nil || !strings.Contains(se, "find(1) failed on the install lock") {
		t.Errorf("err=%v stderr=%q", err, se)
	}
}

// The script is run exactly as Install sends it: a refused lock stops it before
// the install (the fake go) runs.
func TestBuildScriptStopsWhenTheLockIsRefused(t *testing.T) {
	home := t.TempDir()
	e := newEnv(t, map[string]string{"id": "exit 1\n"})
	marker := filepath.Join(t.TempDir(), "installed")
	goBin := filepath.Join(home, "sdk", "go1.99.9", "bin")
	if err := os.MkdirAll(goBin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(goBin, "go"), []byte("#!/bin/sh\ntouch "+marker+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", "-c", buildScript(`"$HOME/.cache/offload/bin/v1"`, "1.99.9", "v1.0.0"))
	cmd.Env = append(os.Environ(), "HOME="+home, "PATH="+e.bin+":"+os.Getenv("PATH"))
	if err := cmd.Run(); err == nil {
		t.Error("the script went on after the lock was refused")
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("the install ran without its lock")
	}
}

// Several installs started together from nothing (they race to create the
// directory and the file) never hold the lock at the same time: each logs "in",
// sleeps, logs "out", and the log must alternate.
func TestConcurrentInstallsNeverOverlap(t *testing.T) {
	e := newEnv(t, nil)
	log := filepath.Join(t.TempDir(), "events")
	const n = 6
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tail := "echo in >> " + log + "; sleep 0.2; echo out >> " + log
			cmd := e.command(context.Background(), e.script(tail))
			out, err := cmd.CombinedOutput()
			if err != nil {
				errs[i] = &runErr{err, string(out)}
			}
		}()
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("install %d: %v", i, err)
		}
	}
	b, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Fields(string(b))
	if len(got) != 2*n {
		t.Fatalf("%d events, want %d: %v", len(got), 2*n, got)
	}
	for i, ev := range got {
		if want := []string{"in", "out"}[i%2]; ev != want {
			t.Fatalf("two installs held the lock together: %v", got)
		}
	}
}

type runErr struct {
	err error
	out string
}

func (r *runErr) Error() string { return r.err.Error() + ": " + r.out }

// agentLock takes the lock the way the agent's tryLock does (LOCK_EX|LOCK_NB on
// the file) and reports whether it got it.
func agentLock(t *testing.T, path string) (release func(), got bool) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if err != syscall.EWOULDBLOCK {
			t.Fatal(err)
		}
		return func() {}, false
	}
	return func() { f.Close() }, true
}

// An install and a trim (which takes install.lock first, internal/agent
// whileIdle) never hold it together, in both orders.
func TestInstallAndTrimNeverOverlap(t *testing.T) {
	// 1. the trim holds it: the install waits, and goes on once it is released
	e := newEnv(t, nil)
	if se, err := e.run(""); err != nil { // creates the directory and the file
		t.Fatalf("%v: %s", err, se)
	}
	release, got := agentLock(t, e.lf)
	if !got {
		t.Fatal("could not take the lock on a fresh file")
	}
	marker := filepath.Join(t.TempDir(), "started")
	cmd := e.command(context.Background(), e.script("touch "+marker))
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(700 * time.Millisecond)
	if _, err := os.Stat(marker); err == nil {
		t.Error("the install ran while a trim held the lock")
	}
	release()
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Error("the install never ran after the trim released the lock")
	}
	// 2. the install holds it: a trim's tryLock fails until it ends
	held := filepath.Join(t.TempDir(), "held")
	cmd = e.command(context.Background(), e.script("touch "+held+"; sleep 1"))
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(held); err == nil {
			break
		}
		if time.Now().After(deadline) {
			_ = cmd.Process.Kill()
			t.Fatal("the install never started")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if release, got := agentLock(t, e.lf); got {
		release()
		t.Error("a trim took the lock while an install held it")
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	if release, got := agentLock(t, e.lf); !got {
		t.Error("the lock was not released when the install ended")
	} else {
		release()
	}
}
