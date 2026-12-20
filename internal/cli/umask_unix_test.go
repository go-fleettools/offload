//go:build !windows

package cli

import (
	"syscall"
	"testing"
)

// The job inherits the agent's umask. With the host's own (002 on Debian) the
// directories a test makes are writable by the group, so a program that refuses
// such a directory fails on that host only: the agent always runs under 022.
func TestAgentRunsUnderAFixedUmask(t *testing.T) {
	for _, host := range []int{0o002, 0o000, 0o077} {
		t.Setenv("HOME", t.TempDir())
		old := syscall.Umask(host)
		_, _, err := runT(t, Deps{}, nil, "agent") // an empty stdin: it stops at the request
		got := syscall.Umask(old)
		if got != 0o022 {
			t.Errorf("host umask %03o: the agent ran under %03o, want 022 (%v)", host, got, err)
		}
	}
}
