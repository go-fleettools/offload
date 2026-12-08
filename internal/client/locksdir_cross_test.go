// Linux only: the install script runs on the Linux remote and takes its lock
// through /dev/fd/N, which resolves to the open file on Linux, not on macOS.

//go:build linux

package client

import (
	"os"
	"testing"

	"github.com/go-fleettools/offload/internal/agent"
)

// The install script (shell) and the agent (Go) judge the locks directory with
// one predicate: for every shape they must give the same verdict, or a trim and
// an install would disagree about which directory holds the lock.
func TestInstallScriptAndAgentAgreeOnTheLocksDirectory(t *testing.T) {
	requireDevFd(t)
	shapes := []struct {
		name  string
		build func(e *env)
	}{
		{"0700", func(e *env) { e.lockDir(0o700) }},
		{"0755", func(e *env) { e.lockDir(0o755) }},
		{"0750", func(e *env) { e.lockDir(0o750) }},
		{"0711", func(e *env) { e.lockDir(0o711) }},
		{"setgid 02755", func(e *env) { e.lockDir(0o755 | os.ModeSetgid) }},
		{"0770", func(e *env) { e.lockDir(0o770) }},
		{"0720", func(e *env) { e.lockDir(0o720) }},
		{"0775", func(e *env) { e.lockDir(0o775) }},
		{"0775 of a foreign group", func(e *env) {
			e.lockDir(0o775)
			chgrpForeign(e.t, e.l)
		}},
		{"0700 of another owner", func(e *env) {
			e.lockDir(0o700)
			chownForeign(e.t, e.l)
		}},
		{"0755 of another owner", func(e *env) {
			e.lockDir(0o755)
			chownForeign(e.t, e.l)
		}},
		{"0702", func(e *env) { e.lockDir(0o702) }},
		{"0777", func(e *env) { e.lockDir(0o777) }},
		{"a symlink", func(e *env) {
			target := e.b + "/real"
			if err := os.MkdirAll(target, 0o700); err != nil {
				t.Fatal(err)
			}
			mustSymlink(t, target, e.l)
		}},
		{"a file", func(e *env) {
			if err := os.MkdirAll(e.b, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(e.l, nil, 0o700); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, s := range shapes {
		t.Run(s.name, func(t *testing.T) {
			e := newEnv(t, nil)
			s.build(e)
			_, scriptErr := e.run("")
			agentErr := agent.CheckLocksDir(e.l)
			if (scriptErr == nil) != (agentErr == nil) {
				t.Errorf("the script says %v, the agent says %v", scriptErr, agentErr)
			}
		})
	}
}
