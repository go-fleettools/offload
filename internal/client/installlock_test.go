// Linux only: the install script runs on the Linux remote and takes its lock
// through /dev/fd/N, which resolves to the open file on Linux, not on macOS.

//go:build linux

package client

import (
	"context"
	"fmt"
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
		f, err := os.OpenFile(a[2], os.O_RDWR, 0)
		if err != nil {
			os.Exit(1)
		}
		fd = int(f.Fd())
	}
	// FLOCK_NEEDS_RW=1 behaves like flock(2) over NFSv4, which is emulated with
	// a byte-range lock and so needs a descriptor open for writing.
	if os.Getenv("FLOCK_NEEDS_RW") == "1" {
		fl, _, e := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), syscall.F_GETFL, 0)
		if e != 0 || int(fl)&syscall.O_ACCMODE != syscall.O_RDWR {
			os.Stderr.WriteString("flock: Bad file descriptor\n")
			os.Exit(1)
		}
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

var (
	flockOnce sync.Once
	flockPath string
	flockErr  error
)

// realFlock builds the test flock once per test binary (under sharedBase, which
// TestMain removes) and returns its path.
func realFlock(t *testing.T) string {
	t.Helper()
	flockOnce.Do(func() {
		src := filepath.Join(sharedBase, "flocksrc")
		if flockErr = os.MkdirAll(src, 0o755); flockErr != nil {
			return
		}
		if flockErr = os.WriteFile(filepath.Join(src, "main.go"), []byte(flockSource), 0o644); flockErr != nil {
			return
		}
		if flockErr = os.WriteFile(filepath.Join(src, "go.mod"), []byte("module flock\n\ngo 1.21\n"), 0o644); flockErr != nil {
			return
		}
		flockPath = filepath.Join(sharedBase, "flock")
		cmd := exec.Command("go", "build", "-o", flockPath, ".")
		cmd.Dir = src
		if out, err := cmd.CombinedOutput(); err != nil {
			flockErr = &runErr{err, string(out)}
		}
	})
	if flockErr != nil {
		t.Fatalf("building the test flock: %v", flockErr)
	}
	return flockPath
}

// env is one installLock run: an offload directory B and a PATH whose front
// holds the real flock and any fake programs.
type env struct {
	t       *testing.T
	bin     string
	b       string
	l       string
	lf      string
	mut     func(string) string // rewrites the whole script (a mutant)
	noFlock bool                // PATH holds no flock at all
	shell   []string            // the login shell and its arguments, before -c; nil: sh
	environ []string            // added to the environment
}

// loginShells are the shells ssh may hand the remote command to. The script is
// sent as `exec sh -c '<script>'`, so each of them only has to run that one
// line. Under CI a shell that is not installed fails the test.
var loginShells = [][]string{{"dash"}, {"bash"}, {"zsh"}, {"ksh"}, {"mksh"}, {"busybox", "sh"}, {"tcsh"}, {"fish"}}

// eachShell runs fn once per login shell, as a subtest.
func eachShell(t *testing.T, parallel bool, fn func(t *testing.T, shell []string)) {
	t.Helper()
	requireDevFd(t)
	for _, argv := range loginShells {
		t.Run(strings.Join(argv, " "), func(t *testing.T) {
			p, err := exec.LookPath(argv[0])
			if err != nil {
				if os.Getenv("CI") != "" {
					t.Fatalf("the login shell %s is declared and not installed: %v", argv[0], err)
				}
				t.Skip(err)
			}
			shell := append([]string{p}, argv[1:]...)
			requirePathCommands(t, shell)
			if parallel {
				t.Parallel()
			}
			fn(t, shell)
		})
	}
}

// requirePathCommands skips a shell that does not run the commands of PATH: a
// BusyBox built to prefer its applets runs its own find, id and mkdir, so the
// failing ones of the scenarios are never called and prove nothing. Under CI
// that is a failure.
func requirePathCommands(t *testing.T, shell []string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "id"), []byte("#!/bin/sh\necho from-path\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(shell[0], append(shell[1:len(shell):len(shell)], "-c", "exec sh -c id")...)
	cmd.Env = []string{"PATH=" + dir + string(os.PathListSeparator) + os.Getenv("PATH"), "HOME=" + dir}
	out, err := cmd.CombinedOutput()
	if err == nil && strings.TrimSpace(string(out)) == "from-path" {
		return
	}
	why := strings.Join(shell, " ") + " does not run the commands of PATH (a BusyBox that prefers its applets): " + errStr(err) + ", " + strings.TrimSpace(string(out))
	if os.Getenv("CI") != "" {
		t.Fatal(why)
	}
	t.Skip(why)
}

func requireDevFd(t *testing.T) {
	t.Helper()
	// The script judges the opened descriptor with `[ "$F" -ef /dev/fd/9 ]`, which
	// needs a /dev/fd that resolves to the file (Linux; macOS's fdescfs sits on
	// another device). The hosts it is installed on have flock(1), so are Linux.
	probe := filepath.Join(t.TempDir(), "p")
	if err := os.WriteFile(probe, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := exec.Command("sh", "-c", `exec 9<>"$1"; [ "$1" -ef /dev/fd/9 ]`, "sh", probe).Run(); err != nil {
		if os.Getenv("CI") != "" {
			t.Fatalf("this host's /dev/fd does not resolve to the open file: %v", err)
		}
		t.Skip("this host's /dev/fd does not resolve to the open file (not Linux): run these tests on Linux")
	}
}

// testSh, when set, makes the `sh` that runs the script (the one `exec sh -c`
// finds first in PATH) that program, whatever the login shell is: mksh and ksh93
// close descriptor 9 when they run another program. Set only by sequential tests.
var testSh string

func newEnv(t *testing.T, fakes map[string]string) *env {
	t.Helper()
	// Under sharedBase with a plain name: a test name with a space or a
	// parenthesis in the path would break the unquoted B= of the script.
	root, err := os.MkdirTemp(sharedBase, "env-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(root, "offload", "locks"), 0o700); _ = os.RemoveAll(root) })
	e := &env{t: t, bin: filepath.Join(root, "bin"), b: filepath.Join(root, "offload")}
	for _, d := range []string{e.bin, e.b} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(realFlock(t), filepath.Join(e.bin, "flock")); err != nil {
		t.Fatal(err)
	}
	if testSh != "" {
		p, err := exec.LookPath(testSh)
		if err != nil {
			if os.Getenv("CI") != "" {
				t.Fatalf("%s is not installed: %v", testSh, err)
			}
			t.Skip(err)
		}
		if err := os.Symlink(p, filepath.Join(e.bin, "sh")); err != nil {
			t.Fatal(err)
		}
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
	p := filepath.Join(e.bin, name)
	_ = os.Remove(p) // never write through the flock link
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		e.t.Fatal(err)
	}
}

// script is the installLock prefix as run by `set -e` sh, then tail.
func (e *env) script(tail string) string {
	s := "set -e; umask 022; B=" + e.b + "; " + installLock + tail
	if e.mut != nil {
		s = e.mut(s)
	}
	return s
}

func (e *env) command(ctx context.Context, script string) *exec.Cmd {
	// exactly what Install sends: the login shell runs `exec sh -c '<script>'`
	argv := e.shell
	if argv == nil {
		argv = []string{"sh"}
	}
	cmd := exec.CommandContext(ctx, argv[0], append(slices.Clone(argv[1:]), "-c", wrapPosix(script))...)
	path := e.bin + ":" + os.Getenv("PATH")
	if e.noFlock {
		_ = os.Remove(filepath.Join(e.bin, "flock"))
		path = e.bin + ":" + toolsOnly(e.t)
	}
	cmd.Env = append(append(os.Environ(), "PATH="+path), e.environ...)
	return cmd
}

type result struct {
	se   string
	err  error
	hung bool
}

// exec runs the script and waits at most limit: a refusal that blocked (on a
// FIFO) is a hung result, the process is killed.
func (e *env) exec(script string, limit time.Duration) result {
	e.t.Helper()
	cmd := e.command(context.Background(), script)
	var se strings.Builder
	cmd.Stderr = &se
	if err := cmd.Start(); err != nil {
		e.t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return result{se: se.String(), err: err}
	case <-time.After(limit):
		_ = cmd.Process.Kill()
		<-done
		return result{se: se.String(), hung: true}
	}
}

// run runs the script with a tail that writes a marker: the marker must exist
// exactly when the script succeeded.
func (e *env) run(tail string) (stderr string, err error) {
	e.t.Helper()
	marker := filepath.Join(e.t.TempDir(), "ran")
	r := e.exec(e.script(tail+"touch "+marker), 20*time.Second)
	if r.hung {
		e.t.Fatalf("the script did not finish in 20 s (blocked on the lock file?): %s", r.se)
	}
	_, serr := os.Stat(marker)
	if (serr == nil) != (r.err == nil) {
		e.t.Errorf("later command ran=%v but script err=%v", serr == nil, r.err)
	}
	return r.se, r.err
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

// toolsOnly returns a directory holding links to the tools the script needs
// except flock, so PATH can be cut down to it.
func toolsOnly(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	for _, n := range []string{"id", "find", "mkdir", "touch", "true", "sh"} {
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

func mustSymlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Skip(err)
	}
}

func sameLstat(a, b os.FileInfo) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return os.SameFile(a, b)
}

// scen is one situation the install lock must judge. ok: the script must
// succeed (keep: the lock file must be the same, untruncated; modes: the
// directory 0700 and the file 0600 under umask 022). Otherwise it must refuse
// (non-zero exit, not hung) with every msgs on stderr ({L} and {F} stand for the
// paths), and leave every path, mode and victim as it was.
type scen struct {
	name    string
	setup   func(t *testing.T, e *env, victim string)
	fakes   func(realFind string) map[string]string
	noFlock bool
	msgs    []string
	ok      bool
	keep    bool
	modes   bool
	creates bool // the refusal comes after the script made the absent paths
	environ []string
}

// v021InstallLock is the install lock of v0.2.1, verbatim (git show
// v0.2.1:internal/client/ssh.go, installLock): the state it left on a host is
// the starting point of the upgrade scenario.
const v021InstallLock = `L="$B/locks"; mkdir -p "$L"; ` +
	`command -v flock >/dev/null || { echo "flock(1) is needed on the host to install the agent" >&2; exit 1; }; ` +
	`exec 9>>"$L/install.lock"; flock -w 600 9; `

// leftByV021 runs the v0.2.1 script under the umask and requires the locks
// directory mode it leaves. The old script has no `9<&9`, so it runs under the
// system sh whatever sh the test under way substitutes for the new one.
func (e *env) leftByV021(umask, wantMode os.FileMode) {
	e.t.Helper()
	sh := filepath.Join(e.bin, "sh")
	hidden := sh + ".hidden"
	if err := os.Rename(sh, hidden); err == nil {
		defer func() { _ = os.Rename(hidden, sh) }()
	}
	cmd := e.command(context.Background(), fmt.Sprintf("set -e; umask %03o; B=%s; %strue", umask, e.b, v021InstallLock))
	if out, err := cmd.CombinedOutput(); err != nil {
		e.t.Fatalf("v0.2.1 script: %v: %s", err, out)
	}
	if di, err := os.Stat(e.l); err != nil || di.Mode().Perm() != wantMode {
		e.t.Fatalf("v0.2.1 under umask %03o did not leave mode %04o: %v %v", umask, wantMode, di, err)
	}
	if err := os.WriteFile(e.lf, []byte("keep"), 0o644); err != nil {
		e.t.Fatal(err)
	}
}

// swapAfterOpen is a find that replaces the lock file right after the script
// opened it (the check of the descriptor, find -L /dev/fd/9). The fake lives
// in <root>/bin and the lock file in <root>/offload/locks.
func swapAfterOpen(realFind, swap string) string {
	return `case "$1" in -L) ` + realFind + ` "$@"; r=$?; f=${0%/*}/../offload/locks/install.lock
` + swap + `
exit $r;; esac
exec ` + realFind + ` "$@"
`
}

// swapAfterCheck is a find that, right after the script judged the lock file
// ($1 ends in install.lock, the call that has -links), replaces that file by
// what `swap` makes: the window between the check and the open.
func swapAfterCheck(realFind, swap string) string {
	return `case "$*" in *install.lock*-links*) ` + realFind + ` "$@"; r=$?; f=$1
` + swap + `
exit $r;; esac
exec ` + realFind + ` "$@"
`
}

const otherUID = "4242424"

// asOtherOwner is a find that tests -user against another uid for the paths
// selected by the case pattern, so ONE of the two owner checks sees a stranger.
func asOtherOwner(realFind, pattern string) string {
	return `case "$1" in ` + pattern + `) ;; *) exec ` + realFind + ` "$@";; esac
p=; for a in "$@"; do shift; if [ "$p" = -user ]; then set -- "$@" ` + otherUID + `; else set -- "$@" "$a"; fi; p=$a; done
exec ` + realFind + ` "$@"
`
}

func scenarios() []scen {
	byHand := []string{"{F}", "move it aside"}
	return []scen{
		{name: "fresh install", ok: true, modes: true},
		{name: "healthy lock kept", ok: true, keep: true, setup: func(t *testing.T, e *env, victim string) {
			e.lockDir(0o700)
			if err := os.WriteFile(e.lf, []byte("keep"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "symlink to a file", msgs: byHand, setup: func(t *testing.T, e *env, victim string) {
			e.lockDir(0o700)
			mustSymlink(t, victim, e.lf)
		}},
		{name: "symlink to a directory", msgs: byHand, setup: func(t *testing.T, e *env, victim string) {
			e.lockDir(0o700)
			d := filepath.Join(filepath.Dir(victim), "vdir")
			if err := os.Mkdir(d, 0o700); err != nil {
				t.Fatal(err)
			}
			mustSymlink(t, d, e.lf)
		}},
		{name: "dangling symlink", msgs: byHand, setup: func(t *testing.T, e *env, victim string) {
			e.lockDir(0o700)
			mustSymlink(t, victim+".nowhere", e.lf)
		}},
		{name: "hard link", msgs: byHand, setup: func(t *testing.T, e *env, victim string) {
			e.lockDir(0o700)
			if err := os.Link(victim, e.lf); err != nil {
				t.Skip(err)
			}
		}},
		{name: "FIFO", msgs: byHand, setup: func(t *testing.T, e *env, victim string) {
			e.lockDir(0o700)
			if err := mkfifo(e.lf); err != nil {
				t.Skip(err)
			}
		}},
		{name: "directory", msgs: byHand, setup: func(t *testing.T, e *env, victim string) {
			e.lockDir(0o700)
			if err := os.Mkdir(e.lf, 0o700); err != nil {
				t.Fatal(err)
			}
		}},
		// accepted: what a v0.2.1 install left (0755), a setgid or group-searchable one
		{name: "locks directory mode 0755", ok: true, setup: func(t *testing.T, e *env, victim string) { e.lockDir(0o755) }},
		{name: "locks directory mode 0750", ok: true, setup: func(t *testing.T, e *env, victim string) { e.lockDir(0o750) }},
		{name: "locks directory setgid 02755", ok: true, setup: func(t *testing.T, e *env, victim string) {
			e.lockDir(0o755)
			if err := os.Chmod(e.l, 0o755|os.ModeSetgid); err != nil {
				t.Skip(err)
			}
		}},
		// refused, with the command that fixes it, never "remove"
		// group-writable is accepted when the group is the caller's own (umask 002)
		{name: "locks directory mode 0770 own group", ok: true, setup: func(t *testing.T, e *env, victim string) { e.lockDir(0o770) }},
		{name: "locks directory mode 0775 own group", ok: true, setup: func(t *testing.T, e *env, victim string) { e.lockDir(0o775) }},
		{name: "locks directory mode 0775 foreign group", msgs: []string{"{L}", "chmod go-w"}, setup: func(t *testing.T, e *env, victim string) {
			e.lockDir(0o775)
			chgrpForeign(t, e.l)
		}},
		{name: "locks directory mode 0707", msgs: []string{"{L}", "chmod go-w"}, setup: func(t *testing.T, e *env, victim string) { e.lockDir(0o707) }},
		{name: "locks directory mode 0777", msgs: []string{"{L}", "chmod go-w"}, setup: func(t *testing.T, e *env, victim string) { e.lockDir(0o777) }},
		{name: "state left by v0.2.1", ok: true, keep: true, setup: func(t *testing.T, e *env, victim string) {
			// the v0.2.1 script itself, under the umask of a default login
			e.leftByV021(0o022, 0o755)
			if err := os.WriteFile(e.lf, []byte("keep"), 0o644); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "state left by v0.2.1 under umask 002", ok: true, keep: true, setup: func(t *testing.T, e *env, victim string) {
			e.leftByV021(0o002, 0o775)
		}},
		{name: "state left by v0.2.1 under umask 027", ok: true, keep: true, setup: func(t *testing.T, e *env, victim string) {
			e.leftByV021(0o027, 0o750)
		}},
		{name: "state left by v0.2.1 under umask 077", ok: true, keep: true, setup: func(t *testing.T, e *env, victim string) {
			e.leftByV021(0o077, 0o700)
		}},
		{name: "FIFO swapped in after the check", creates: true, msgs: []string{"swapped after the check"},
			fakes: func(f string) map[string]string {
				return map[string]string{"find": swapAfterCheck(f, `rm -f "$f"; mkfifo "$f"`)}
			}},
		{name: "symlink swapped in after the check", creates: true, msgs: []string{"swapped after the check"},
			fakes: func(f string) map[string]string {
				return map[string]string{"find": swapAfterCheck(f, `: > "$f.other"; rm -f "$f"; ln -s "$f.other" "$f"`)}
			}},
		{name: "dangling symlink swapped in after the check", creates: true, msgs: []string{"swapped after the check"},
			fakes: func(f string) map[string]string {
				return map[string]string{"find": swapAfterCheck(f, `rm -f "$f"; ln -s "$f.nowhere" "$f"`)}
			}},
		{name: "hard link swapped in after the check", creates: true, msgs: []string{"swapped after the check"},
			fakes: func(f string) map[string]string {
				return map[string]string{"find": swapAfterCheck(f, `: > "$f.other"; ln "$f.other" "$f.o2"; rm -f "$f"; ln "$f.other" "$f"`)}
			}},
		{name: "another file swapped in after the open", creates: true, msgs: []string{"swapped after the check"},
			fakes: func(f string) map[string]string {
				return map[string]string{"find": swapAfterOpen(f, `rm -f "$f"; : > "$f"`)}
			}},
		{name: "descriptor of another owner", creates: true, msgs: []string{"swapped after the check"},
			fakes: func(f string) map[string]string { return map[string]string{"find": asOtherOwner(f, "-L") + "\n"} }},
		{name: "lock file read-only", msgs: []string{"could not open", "{F}", "read-write"}, setup: func(t *testing.T, e *env, victim string) {
			if os.Geteuid() == 0 {
				t.Skip("root writes everything")
			}
			e.lockDir(0o700)
			if err := os.WriteFile(e.lf, nil, 0o400); err != nil {
				t.Fatal(err)
			}
		}},
		// NFSv4: flock needs a descriptor open for writing, and the probe runs on the file
		{name: "flock that needs a read-write descriptor", ok: true, environ: []string{"FLOCK_NEEDS_RW=1"}},
		{name: "locks directory is a symlink", msgs: []string{"{L}", "move it aside"}, setup: func(t *testing.T, e *env, victim string) {
			d := filepath.Join(filepath.Dir(victim), "realdir")
			if err := os.Mkdir(d, 0o700); err != nil {
				t.Fatal(err)
			}
			mustSymlink(t, d, e.l)
		}},
		{name: "locks directory is a file", msgs: []string{"{L}", "move it aside"}, setup: func(t *testing.T, e *env, victim string) {
			if err := os.WriteFile(e.l, nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		// mode 0700 and ours, and a mkdir that does not object: only -type d
		// can tell it from a directory
		{name: "locks directory is a 0700 file", msgs: []string{"{L}", "is not a real directory owned by you"},
			setup: func(t *testing.T, e *env, victim string) {
				if err := os.WriteFile(e.l, nil, 0o700); err != nil {
					t.Fatal(err)
				}
			},
			fakes: func(string) map[string]string { return map[string]string{"mkdir": "exit 0\n"} }},
		{name: "lock file of another owner", msgs: []string{"{F}", "move it aside", "owned by you"},
			setup: func(t *testing.T, e *env, victim string) {
				e.lockDir(0o700)
				if err := os.WriteFile(e.lf, nil, 0o600); err != nil {
					t.Fatal(err)
				}
			},
			fakes: func(f string) map[string]string {
				return map[string]string{"find": asOtherOwner(f, "*install.lock") + "\n"}
			}},
		{name: "locks directory of another owner", msgs: []string{"{L}", "move it aside", "owned by you"},
			setup: func(t *testing.T, e *env, victim string) { e.lockDir(0o700) },
			fakes: func(f string) map[string]string { return map[string]string{"find": asOtherOwner(f, "*locks") + "\n"} }},
		{name: "lock file unreadable", msgs: []string{"could not open", "{F}"}, setup: func(t *testing.T, e *env, victim string) {
			if os.Geteuid() == 0 {
				t.Skip("root reads everything")
			}
			e.lockDir(0o700)
			if err := os.WriteFile(e.lf, nil, 0o000); err != nil {
				t.Fatal(err)
			}
		}},
		// each query fails alone: neither guard shadows the other
		{name: "id -u fails", msgs: []string{"id(1) failed"}, fakes: func(string) map[string]string { return idFailingOn("-u") }},
		{name: "id -g fails", msgs: []string{"id(1) failed"}, fakes: func(string) map[string]string { return idFailingOn("-g") }},
		{name: "find missing", creates: true, msgs: []string{"find(1)"}, fakes: func(string) map[string]string { return map[string]string{"find": "exit 127\n"} }},
		{name: "find rejects its predicates", creates: true, msgs: []string{"find(1)"}, fakes: func(string) map[string]string { return map[string]string{"find": "exit 1\n"} }},
		{name: "find fails on the lock file", msgs: []string{"find(1) failed on the install lock"},
			setup: func(t *testing.T, e *env, victim string) {
				e.lockDir(0o700)
				if err := os.WriteFile(e.lf, nil, 0o600); err != nil {
					t.Fatal(err)
				}
			},
			fakes: func(f string) map[string]string {
				return map[string]string{"find": "case \"$1\" in *install.lock) exit 1;; esac\nexec " + f + " \"$@\"\n"}
			}},
		{name: "mkdir fails", msgs: []string{"could not create"}, fakes: func(string) map[string]string { return map[string]string{"mkdir": "exit 1\n"} }},
		{name: "no flock", msgs: []string{"flock(1) is needed"}, noFlock: true},
		{name: "flock without -w", creates: true, msgs: []string{"does not support -w"}, fakes: func(string) map[string]string {
			return map[string]string{"flock": "echo 'flock: unrecognized option: w' >&2\nexit 1\n"}
		}},
		{name: "flock wait times out", creates: true, msgs: []string{"could not take the agent's install lock"}, fakes: func(string) map[string]string {
			return map[string]string{"flock": "case \"$*\" in \"-w 600 9\") exit 1;; esac\nexit 0\n"}
		}},
	}
}

// judgeHung is judge's verdict for a script killed at its time limit. A timeout
// is not an asserted failure (a slow host looks the same), so a mutant is never
// counted as caught by it; on the unmutated script it is still a failure.
const judgeHung = "the script hung (killed at the time limit)"

// assertedFailure reports whether a judge verdict is an asserted failure.
func assertedFailure(why string) bool { return why != "" && why != judgeHung }

// judge runs the scenario against the script as rewritten by mut (nil: as it is)
// and returns why it went wrong, or "".
func judge(t *testing.T, s scen, shell []string, mut func(string) string, limit time.Duration) string {
	t.Helper()
	realFind, err := exec.LookPath("find")
	if err != nil {
		t.Skip(err)
	}
	var fakes map[string]string
	if s.fakes != nil {
		fakes = s.fakes(realFind)
	}
	e := newEnv(t, fakes)
	e.mut, e.noFlock, e.shell, e.environ = mut, s.noFlock, shell, s.environ
	victim := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(victim, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	if s.setup != nil {
		s.setup(t, e, victim)
	}
	beforeL, _ := os.Lstat(e.l)
	beforeF, _ := os.Lstat(e.lf)
	var ents []string
	if beforeL != nil && beforeL.IsDir() {
		ents = dirNames(t, e.l)
	}
	r := e.exec(e.script("touch "+filepath.Join(e.b, "ran")), limit)
	_, ranErr := os.Stat(filepath.Join(e.b, "ran"))
	if r.hung {
		return judgeHung
	}
	if (ranErr == nil) != (r.err == nil) {
		return "the later command ran=" + boolStr(ranErr == nil) + " but the script's status is " + errStr(r.err)
	}
	if s.ok {
		if r.err != nil {
			return "refused a good lock: " + r.se
		}
		fi, err := os.Lstat(e.lf)
		if err != nil {
			return "the lock file is missing"
		}
		if s.keep {
			if b, _ := os.ReadFile(e.lf); string(b) != "keep" || !sameLstat(beforeF, fi) {
				return "the lock file was truncated or replaced"
			}
		}
		if s.modes {
			di, _ := os.Stat(e.l)
			if di == nil || di.Mode().Perm() != 0o700 || fi.Mode().Perm() != 0o600 {
				return "the created modes are not 0700/0600 under umask 022"
			}
		}
		return ""
	}
	if r.err == nil {
		return "went on over a bad lock"
	}
	for _, m := range s.msgs {
		m = strings.NewReplacer("{L}", e.l, "{F}", e.lf).Replace(m)
		if !strings.Contains(r.se, m) {
			return "the message lacks " + m + ": " + r.se
		}
	}
	afterL, _ := os.Lstat(e.l)
	afterF, _ := os.Lstat(e.lf)
	if s.creates {
		afterL, afterF, ents = beforeL, beforeF, nil
	}
	if !sameLstat(beforeL, afterL) || !sameLstat(beforeF, afterF) {
		return "a path was replaced, removed or created"
	}
	if beforeL != nil && afterL != nil && beforeL.Mode() != afterL.Mode() {
		return "the locks directory was chmod'ed"
	}
	if beforeF != nil && afterF != nil && beforeF.Mode() != afterF.Mode() {
		return "the lock was chmod'ed"
	}
	if ents != nil && !slices.Equal(ents, dirNames(t, e.l)) {
		return "the locks directory changed"
	}
	if fi, err := os.Stat(victim); err != nil || fi.Size() != 4 || fi.Mode().Perm() != 0o644 {
		return "the victim was touched"
	}
	if _, err := os.Lstat(victim + ".nowhere"); err == nil {
		return "a dangling symlink was written through"
	}
	return ""
}

func boolStr(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

func errStr(err error) string {
	if err == nil {
		return "success"
	}
	return err.Error()
}

// idFailingOn is a fake id(1) that fails for one option and runs the real one
// for the others.
func idFailingOn(opt string) map[string]string {
	real, err := exec.LookPath("id")
	if err != nil {
		return map[string]string{"id": "exit 1\n"}
	}
	return map[string]string{"id": "if [ \"$1\" = " + opt + " ]; then exit 1; fi\nexec " + real + " \"$@\"\n"}
}

func dirNames(t *testing.T, dir string) []string {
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

// Every scenario goes as stated against the script as it is: a good lock is
// taken and kept, every other shape (and every failing tool) refuses under
// `set -e` on a real flock, and nothing is renamed, truncated, chmod'ed,
// removed or created.
// It does so under every login shell of loginShells.
func TestInstallLockScenarios(t *testing.T) {
	eachShell(t, true, func(t *testing.T, shell []string) {
		for _, s := range scenarios() {
			t.Run(s.name, func(t *testing.T) {
				if why := judge(t, s, shell, nil, 20*time.Second); why != "" {
					t.Error(why)
				}
			})
		}
	})
}

// mutant is a rewrite of the script that removes one guard. Each must make at
// least one scenario go wrong (shell mutation coverage: the guards of the
// install script are not seen by mutsweep, which reads Go). A target that is not
// in the script is a failure: the table would be stale.
type mutant struct {
	name, from, to string
}

// skipGuard turns `CMD || { ...; }` into `CMD || :; true || { ...; }`: the
// command still runs, its failure is ignored, the refusal never fires.
func skipGuard(name, cmd string) mutant {
	return mutant{name, cmd + " ||", cmd + " || :; true ||"}
}

var mutants = []mutant{
	{"find -user on the directory", `-prune -type d -user "$U"`, `-prune -type d`},
	{"find -user on the lock file", `-prune -type f -links 1 -user "$U"`, `-prune -type f -links 1`},
	{"find -user on the descriptor", `/dev/fd/9 -prune -type f -links 1 -user "$U"`, `/dev/fd/9 -prune -type f -links 1`},
	{"find group-write test (foreign group)", ` "(" ! -perm -020 -o -group "$G" ")"`, ``},
	{"find group test accepts any group", ` ! -perm -020 -o -group "$G" ")"`, ` ")"`},
	{"find ! -perm -002 (others write)", ` ! -perm -002 "("`, ` "("`},
	{"find -links 1 on the lock file", `-prune -type f -links 1 -user "$U") ||`, `-prune -type f -user "$U") ||`},
	{"find -links 1 on the descriptor", `/dev/fd/9 -prune -type f -links 1`, `/dev/fd/9 -prune -type f`},
	{"find -type f on the lock file", `-prune -type f -links 1 -user "$U") ||`, `-prune -links 1 -user "$U") ||`},
	{"find -type d on the directory", `-prune -type d -user`, `-prune -user`},
	{"the non-regular test before creating", `[ -n "$NR" ] ||`, `false ||`},
	{"umask 077 of the directory", `( umask 077; mkdir -p "$L" )`, `( mkdir -p "$L" )`},
	{"umask 077 of the file", `( umask 077; : <>"$F" )`, `( : <>"$F" )`},
	{"the create truncates", `( umask 077; : <>"$F" )`, `( umask 077; : >"$F" )`},
	{"the open is read-only", `exec 9<>"$F"`, `exec 9<"$F"`},
	{"the descriptor judgement", `[ -n "$K" ] && `, ``},
	{"the path judgement after the open", `[ -n "$P" ] && `, ``},
	{"the same-file judgement", ` && [ "$F" -ef /dev/fd/9 ]`, ``},
	{"the descriptor kept open for find (mksh as sh)", `9<&9 find -L`, `find -L`},
	{"the descriptor kept open for flock (mksh as sh)", `9<&9 flock -w 600 9`, `flock -w 600 9`},
	skipGuard("the id failure exit", `U=$(id -u)`),
	skipGuard("the mkdir failure exit", `( umask 077; mkdir -p "$L" )`),
	skipGuard("the id -g failure exit", `G=$(id -g)`),
	skipGuard("the directory find failure exit", `D=$(find "$L" -prune -type d -user "$U" ! -perm -002 "(" ! -perm -020 -o -group "$G" ")")`),
	skipGuard("the lock find failure exit", `J=$(find "$F" -prune -type f -links 1 -user "$U")`),
	// the open is tried in a subshell: a failed redirection of the special
	// builtin exec ends a POSIX shell (dash) before any `||` could run
	skipGuard("the open failure exit", `( : <>"$F" ) 2>/dev/null`),
	skipGuard("the flock wait failure exit", `flock -w 600 9`),
	{"the directory refusal", `[ -n "$D" ] ||`, `true ||`},
	{"the lock file refusal", `[ -n "$J" ] ||`, `true ||`},
	{"command -v flock", `command -v flock >/dev/null ||`, `true ||`},
	{"the flock before the open", `flock -w 600 9 ||`, `true ||`},
}

// `set -e` is deliberately not a mutant: every step of the lock tests its own
// status, so removing it from the prefix changes nothing (an equivalent mutant,
// which no scenario can kill and none is claimed to).

func TestInstallLockMutantsAreAllCaught(t *testing.T) {
	scens := scenarios()
	for _, m := range mutants {
		if !strings.Contains("set -e; umask 022; B=x; "+installLock, m.from) {
			t.Fatalf("the script no longer contains %q: update the table", m.from)
		}
	}
	eachShell(t, true, func(t *testing.T, shell []string) {
		for _, m := range mutants {
			if strings.Contains(m.name, "mksh as sh") {
				continue // needs mksh as the sh: TestInstallLockUnderMkshAndKshAsSh
			}
			t.Run(m.name, func(t *testing.T) {
				t.Parallel()
				mut := func(s string) string { return strings.Replace(s, m.from, m.to, 1) }
				for _, s := range scens {
					if why := judge(t, s, shell, mut, 4*time.Second); assertedFailure(why) {
						t.Logf("caught by %q: %s", s.name, strings.TrimSpace(why))
						return
					}
				}
				t.Errorf("the mutant %q -> %q survives every scenario: add one that kills it", m.from, m.to)
			})
		}
	})
}

// With mksh or ksh93 as the `sh` that runs the script, every scenario must give
// the same verdicts as with dash, and the two `9<&9` guards must be needed.
func TestInstallLockUnderMkshAndKshAsSh(t *testing.T) {
	requireDevFd(t)
	for _, sh := range []string{"mksh", "ksh"} {
		t.Run(sh, func(t *testing.T) {
			testSh = sh
			t.Cleanup(func() { testSh = "" })
			for _, s := range scenarios() {
				if why := judge(t, s, []string{"bash"}, nil, 8*time.Second); why != "" {
					t.Errorf("scenario %q under sh=%s: %s", s.name, sh, strings.TrimSpace(why))
				}
			}
			for _, m := range mutants {
				if !strings.Contains(m.name, "mksh as sh") {
					continue
				}
				mut := func(s string) string { return strings.Replace(s, m.from, m.to, 1) }
				caught := false
				for _, s := range scenarios() {
					if assertedFailure(judge(t, s, []string{"bash"}, mut, 8*time.Second)) {
						caught = true
						break
					}
				}
				if !caught && sh == "mksh" {
					t.Errorf("the mutant %q survives with mksh as sh", m.name)
				}
			}
		})
	}
}

// The install and upload scripts create the install directory 0700 whatever the
// login umask is; the mutant that drops the umask must be seen.
func TestBuildScriptCreatesItsDirectoryPrivately(t *testing.T) {
	for _, mutate := range []bool{false, true} {
		e := newEnv(t, nil)
		home := t.TempDir()
		script := buildScript(`"$HOME/.cache/offload/bin/v1"`, "1.99.9", "v1.0.0")
		if mutate {
			if !strings.Contains(script, "( umask 077; mkdir") {
				t.Fatal("buildScript no longer creates its directory under umask 077: update the test")
			}
			script = strings.Replace(script, "( umask 077; mkdir", "( mkdir", 1)
		}
		cmd := exec.Command("sh", "-c", "umask 022; "+script)
		cmd.Env = append(os.Environ(), "HOME="+home, "PATH="+e.bin+":"+os.Getenv("PATH"))
		_ = cmd.Run() // the fake go is absent: the script ends after the lock
		fi, err := os.Stat(filepath.Join(home, ".cache", "offload", "bin", "v1"))
		if err != nil {
			t.Fatalf("mutate=%v: %v", mutate, err)
		}
		if got := fi.Mode().Perm() == 0o700; got == mutate {
			t.Errorf("mutate=%v: install directory mode %v", mutate, fi.Mode().Perm())
		}
	}
}

func TestShQuote(t *testing.T) {
	for _, in := range []string{"plain", "it's", "a b", "$(x)", "''", ""} {
		out, err := exec.Command("sh", "-c", "printf %s "+shQuote(in)).Output()
		if err != nil || string(out) != in {
			t.Errorf("shQuote(%q) round-trips to %q (%v)", in, out, err)
		}
	}
	if got := wrapPosix("echo hi"); got != "exec sh -c 'echo hi'" {
		t.Errorf("wrapPosix = %q", got)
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
	eachShell(t, false, concurrentInstalls)
}

func concurrentInstalls(t *testing.T, shell []string) {
	e := newEnv(t, nil)
	e.shell = shell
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
	eachShell(t, false, installAndTrim)
}

func installAndTrim(t *testing.T, shell []string) {
	// 1. the trim holds it: the install waits, and goes on once it is released
	e := newEnv(t, nil)
	e.shell = shell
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
