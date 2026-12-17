//go:build unix

package perfstat

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// maxProbe is how many descriptors the helper looks at.
const maxProbe = 256

// highFd is the high-numbered descriptor the parent also holds, well above 4.
const highFd = 200

// isOpen asks the kernel with dup(2), which opens (and here at once closes) a
// descriptor of its own. os.NewFile is not used: for a non-blocking descriptor
// it creates the runtime's poller, whose epoll descriptor then showed up as
// fd 3 on CI and made a correct stage 2 look wrong.
func isOpen(fd int) bool {
	n, err := syscall.Dup(fd)
	if err != nil {
		return false
	}
	_ = syscall.Close(n)
	return true
}

// runtimeOwned reports a descriptor the Go runtime of the listing helper opened
// for itself: epoll and eventfd (anon_inode:...), and the cgroup cpu.max file
// that Go 1.25+ keeps open to size GOMAXPROCS (seen as fd 3 on CI). They are
// not ones stage 2 left open; the leak this test hunts is a file inherited from
// the parent (here /dev/null), which matches neither.
func runtimeOwned(fd int) bool {
	target, err := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", fd))
	return err == nil && (strings.HasPrefix(target, "anon_inode:") || strings.HasPrefix(target, "/sys/fs/cgroup/"))
}

// TestHelperDrop is not a test: the parent re-executes the test binary into it
// to run stage 2 for real (Drop execs and never returns).
func TestHelperDrop(t *testing.T) {
	setpriv := os.Getenv("PERFSTAT_HELPER_SETPRIV")
	if setpriv == "" {
		t.Skip("helper for TestDropClosesEveryDescriptorAbove2")
	}
	// the control: the descriptor the parent passed must be open here, or the
	// parent's assertion would hold for the wrong reason.
	if !isOpen(3) || !isOpen(4) || !isOpen(highFd) {
		fmt.Fprintln(os.Stderr, "control: fd 3, 4 or the high one is not open before Drop")
		os.Exit(4)
	}
	ids := env(map[string]string{"SUDO_UID": "1000", "SUDO_GID": "1000"})
	code := Drop(Paths{Setpriv: setpriv, Env: "/y"}, []string{"--drop", "--", "/bin/true"}, ids, 0, os.Stderr)
	os.Exit(code + 10) // Drop returned: it did not exec
}

// TestHelperListFds is the program stage 2 finally runs: it prints the open
// descriptors it was left with.
func TestHelperListFds(t *testing.T) {
	if os.Getenv("PERFSTAT_HELPER_LIST") == "" {
		t.Skip("helper for TestDropClosesEveryDescriptorAbove2")
	}
	var open []string
	for fd := 0; fd < maxProbe; fd++ {
		if isOpen(fd) && !runtimeOwned(fd) {
			open = append(open, fmt.Sprint(fd))
		}
	}
	fmt.Println("FDS " + strings.Join(open, ","))
	os.Exit(0)
}

// Stage 2 run for real: the parent holds descriptors 3 and 4 open (as perf does
// with --log-fd), and the program stage 2 execs must see only 0, 1 and 2.
func TestDropClosesEveryDescriptorAbove2(t *testing.T) {
	dir := t.TempDir()
	// a stand-in for setpriv: it drops its arguments and runs the listing helper
	// with the one variable it needs (stage 2 itself gives an empty environment).
	fake := filepath.Join(dir, "setpriv")
	body := "#!/bin/sh\nexec /usr/bin/env PERFSTAT_HELPER_LIST=1 " + os.Args[0] + " -test.run='^TestHelperListFds$'\n"
	if err := os.WriteFile(fake, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat("/usr/bin/env"); err != nil {
		t.Skip("no /usr/bin/env")
	}
	// descriptors 3, 4 and highFd in the child (nil entries leave a gap): a
	// closing range whose upper bound is too low would miss the last one.
	extra := make([]*os.File, highFd-2)
	for _, i := range []int{0, 1, highFd - 3} {
		f, err := os.Open(os.DevNull)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		extra[i] = f
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperDrop$")
	cmd.Env = append(os.Environ(), "PERFSTAT_HELPER_SETPRIV="+fake)
	cmd.ExtraFiles = extra
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("stage 2 helper: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "FDS 0,1,2\n") {
		t.Errorf("the program stage 2 runs was left with other descriptors than 0-2:\n%s", out)
	}
}
