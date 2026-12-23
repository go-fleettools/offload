//go:build !windows

package cli

import (
	"syscall"
	"testing"
)

// The job inherits the agent's umask. With the host's own (002 on Debian) the
// directories a test makes are writable by the group, so a program that refuses
// such a directory fails on that host only: the agent takes group and other write
// away, and never gives back a bit the host's umask denies.
func TestAgentTightensTheUmask(t *testing.T) {
	for _, c := range []struct{ host, want int }{
		{0o002, 0o022},
		{0o000, 0o022},
		{0o022, 0o022},
		{0o027, 0o027},
		{0o077, 0o077},
	} {
		t.Setenv("HOME", t.TempDir())
		old := syscall.Umask(c.host)
		_, _, err := runT(t, Deps{}, nil, "agent") // an empty stdin: it stops at the request
		got := syscall.Umask(old)
		if got != c.want {
			t.Errorf("host umask %03o: the agent ran under %03o, want %03o (%v)", c.host, got, c.want, err)
		}
	}
}
