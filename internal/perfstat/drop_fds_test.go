//go:build unix

package perfstat

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// maxProbe is how many descriptors the helper looks at.
const maxProbe = 64

// TestHelperDrop is not a test: the parent re-executes the test binary into it
// to run stage 2 for real (Drop execs and never returns).
func TestHelperDrop(t *testing.T) {
	setpriv := os.Getenv("PERFSTAT_HELPER_SETPRIV")
	if setpriv == "" {
		t.Skip("helper for TestDropClosesEveryDescriptorAbove2")
	}
	// the control: the descriptor the parent passed must be open here, or the
	// parent's assertion would hold for the wrong reason.
	if _, err := os.NewFile(3, "fd3").Stat(); err != nil {
		fmt.Fprintln(os.Stderr, "control: fd 3 is not open before Drop:", err)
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
		if _, err := os.NewFile(uintptr(fd), "probe").Stat(); err == nil {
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
	var extra []*os.File
	for i := 0; i < 2; i++ {
		f, err := os.Open(os.DevNull)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		extra = append(extra, f)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperDrop$")
	cmd.Env = append(os.Environ(), "PERFSTAT_HELPER_SETPRIV="+fake)
	cmd.ExtraFiles = extra // descriptors 3 and 4 in the child
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("stage 2 helper: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "FDS 0,1,2\n") {
		t.Errorf("the program stage 2 runs was left with other descriptors than 0-2:\n%s", out)
	}
}
