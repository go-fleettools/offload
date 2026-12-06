package client

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"sync"

	"github.com/go-fleettools/offload/internal/tree"
	"github.com/go-fleettools/offload/internal/wire"
)

var (
	hostRE    = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._@:-]{0,254}$`)
	versionRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,63}$`)
	goVerRE   = regexp.MustCompile(`^[0-9]{1,2}\.[0-9]{1,3}(\.[0-9]{1,3})?$`)
)

// commandContext is exec.CommandContext; tests replace it to reach the failures
// of a Cmd that cannot get its pipes.
var commandContext = exec.CommandContext

// SSH runs the agent over ssh(1). The remote command is built only from
// validated version strings: ssh joins its remote argv into ONE string for the
// remote shell, so no user data (arguments, paths, environment) is ever put in
// it. All of that travels in the wire protocol on stdin.
type SSH struct {
	Host    string
	Agent   string // directory name under ~/.cache/offload/bin: a tag or dev-<hash>
	Command string // the ssh program; default "ssh"
	Stderr  io.Writer
}

func (s *SSH) check() error {
	if !hostRE.MatchString(s.Host) {
		return &Error{wire.CodeUsage, fmt.Sprintf("host %q is not a plain host name", s.Host)}
	}
	if !versionRE.MatchString(s.Agent) {
		return &Error{wire.CodeUsage, fmt.Sprintf("agent version %q is not a plain version", s.Agent)}
	}
	return nil
}

func (s *SSH) base() []string {
	return []string{
		"-T", "-o", "BatchMode=yes", "-o", "ForwardX11=no", "-o", "ForwardAgent=no",
		"-o", "ClearAllForwardings=yes", "-o", "ConnectTimeout=10",
		"-o", "ServerAliveInterval=15", "-o", "LogLevel=ERROR",
	}
}

func (s *SSH) prog() string {
	if s.Command != "" {
		return s.Command
	}
	return "ssh"
}

// RemoteCommand is the fixed command run on the host.
func (s *SSH) RemoteCommand() string {
	return "exec \"$HOME/.cache/offload/bin/" + s.Agent + "/offload\" agent"
}

type boundedBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *boundedBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if room := 64<<10 - b.buf.Len(); room > 0 {
		b.buf.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}

func (b *boundedBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// Start implements Transport.
func (s *SSH) Start(ctx context.Context) (io.WriteCloser, io.Reader, func() error, error) {
	if err := s.check(); err != nil {
		return nil, nil, nil, err
	}
	args := append(s.base(), "--", s.Host, s.RemoteCommand())
	cmd := commandContext(ctx, s.prog(), args...)
	var errBuf boundedBuf
	cmd.Stderr = &errBuf
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, nil, nil, err
	}
	outp, err := cmd.StdoutPipe()
	if err != nil {
		_ = in.Close()
		return nil, nil, nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, nil, nil, &Error{wire.CodeUnreachable, "cannot run ssh: " + err.Error()}
	}
	var once sync.Once
	var werr error
	wait := func() error {
		once.Do(func() { werr = cmd.Wait() })
		return werr
	}
	return in, &sshOut{r: outp, wait: wait, errs: &errBuf}, wait, nil
}

// sshOut reads the agent's stdout; if ssh ends before sending a single byte it
// classifies why.
type sshOut struct {
	r    io.Reader
	wait func() error
	errs *boundedBuf
	got  bool
}

func (o *sshOut) Read(p []byte) (int, error) {
	n, err := o.r.Read(p)
	if n > 0 {
		o.got = true
	}
	if err != nil && !o.got {
		werr := o.wait()
		var ee *exec.ExitError
		msg := o.errs.String()
		if errors.As(werr, &ee) {
			switch ee.ExitCode() {
			case 127:
				return n, &TransportError{ErrNotInstalled, "the agent is not installed on the host: " + trimMsg(msg)}
			case 255:
				return n, &Error{wire.CodeUnreachable, "host unreachable (ssh: " + trimMsg(msg) + ")"}
			}
		}
		return n, &Error{wire.CodeUnreachable, "the agent exited before starting: " + trimMsg(msg)}
	}
	return n, err
}

func trimMsg(s string) string {
	if len(s) > 400 {
		s = s[:400]
	}
	return clean(string(bytes.TrimSpace([]byte(s))))
}

// Install puts the agent on the host. A tagged agent is built there with the
// host's own toolchain from the published module (through the default proxy
// and checksum database); a local development binary is uploaded instead.
func (s *SSH) Install(ctx context.Context, goVersion, binary string) error {
	if err := s.check(); err != nil {
		return err
	}
	if !goVerRE.MatchString(goVersion) {
		return &Error{wire.CodeUsage, fmt.Sprintf("go version %q", goVersion)}
	}
	var script string
	var stdin io.Reader
	dir := `"$HOME/.cache/offload/bin/` + s.Agent + `"`
	if binary != "" {
		f, err := os.Open(binary)
		if err != nil {
			return &Error{wire.CodeSetup, err.Error()}
		}
		defer f.Close()
		if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() || st.Size() > 512<<20 {
			return &Error{wire.CodeSetup, "agent binary is not a regular file under 512 MiB"}
		}
		stdin = f
		script = uploadScript(dir)
	} else {
		script = buildScript(dir, goVersion, s.Agent)
	}
	args := append(s.base(), "--", s.Host, script)
	cmd := commandContext(ctx, s.prog(), args...)
	var errBuf boundedBuf
	cmd.Stderr, cmd.Stdout = &errBuf, &errBuf
	cmd.Stdin = stdin
	if err := cmd.Run(); err != nil {
		return &Error{wire.CodeSetup, "installing the agent failed: " + clean(err.Error()) + ": " + trimMsg(errBuf.String())}
	}
	return nil
}

// buildScript is the whole remote script of a build-on-the-host install,
// exactly as it is sent (a test runs it as built). Its `set -e` is load-bearing:
// the install lock's subshell relies on it.
func buildScript(dir, goVersion, agent string) string {
	return "set -e; mkdir -p " + dir + `; B="$HOME/.cache/offload"; ` + installLock +
		"GOBIN=" + dir + ` GOTOOLCHAIN=local GOENV=off GOMODCACHE="$B/gomod" GOCACHE="$B/gocache" GOPATH="$B/gopath" ` +
		`"$HOME/sdk/go` + goVersion + `/bin/go" install github.com/go-fleettools/offload/cmd/offload@` + agent
}

// installLock is the start of the remote script of a build-on-the-host
// install. `go install` reads and writes the agent's module cache, which the
// agent's own cache trim cuts only while it holds every core lock and
// install.lock (internal/agent whileIdle, which skips when install.lock is
// held). Taking the same flock here means a trim never runs under an install,
// and an install waits (at most ten minutes) for a trim that already started.
// A host without flock(1) refuses the install rather than running unlocked.
// A wait that expires is an error too: the script says so on stderr (which the
// client prints) and exits 1, it never goes on to install unlocked or fails
// silently. The directory and the lock file are created in a subshell under
// umask 077 (0700 and 0600, and chmod'ed so a pre-existing wider mode is
// narrowed). A lock file that is not a regular file owned by the caller (a
// symlink, a FIFO, another user's file) or that has a second hard link
// (detected with POSIX find: -prune -links 1 prints the path only for a link
// count of one) is REPLACED by a new file renamed over it (rename(2) is atomic:
// the path always names a file, and the old inode is never opened). A find that
// is missing or rejects -links refuses the install, since a lock file that
// cannot be judged is left as it is. The agent (internal/agent tryLock) refuses
// such a file too, so it never locks one the install is about to replace.
// After flock the script checks that the path still names the inode it opened
// (regular, not a symlink, one link; the inode from ls -di is the same before
// the open, after it and after the flock, so the open reached that inode) and
// starts again if not, up to five times: two installs repairing one bad file at once, or a
// file replaced under a waiting install, end with every holder on the SAME
// inode or a refusal, never two installs (or a trim and an install) each
// holding its own. The subshell relies on set -e of the script (never `|| exit`
// after it: a list context turns set -e off inside). The umask of the rest of
// the script is the host's.
const installLock = `L="$B/locks"; F="$L/install.lock"; ` +
	`command -v flock >/dev/null || { echo "flock(1) is needed on the host to install the agent" >&2; exit 1; }; ` +
	`( umask 077; mkdir -p "$L"; chmod 700 "$L" ); ` +
	`n=0; while :; do ` +
	`( umask 077; R=; ` +
	`if [ -e "$F" ] || [ -L "$F" ]; then ` +
	`if [ -d "$F" ] && [ ! -L "$F" ]; then echo "the install lock $F is a directory; refusing to install" >&2; exit 1; fi; ` +
	`if [ -f "$F" ] && [ ! -L "$F" ] && [ -O "$F" ]; then ` +
	`N=$(find "$F" -prune -links 1) || { echo "find(1) with -links is needed on the host to check the install lock; refusing to install" >&2; exit 1; }; ` +
	`[ -n "$N" ] || R=1; ` +
	`else R=1; fi; fi; ` +
	`if [ -n "$R" ]; then T="$F.new.$$"; : > "$T"; chmod 600 "$T"; mv -f "$T" "$F"; ` +
	`else : >> "$F"; chmod 600 "$F"; fi ); ` +
	`X=$(ls -di "$F" 2>/dev/null || :); exec 9>>"$F"; Y=$(ls -di "$F" 2>/dev/null || :); ` +
	`flock -w 600 9 || { echo "could not take the agent's install lock ($F) within 600 seconds: another install or a cache trim holds it; try again" >&2; exit 1; }; ` +
	`Z=$(ls -di "$F" 2>/dev/null || :); ` +
	`if [ -f "$F" ] && [ ! -L "$F" ] && [ "$X" = "$Y" ] && [ "$Y" = "$Z" ] && [ -n "$(find "$F" -prune -links 1)" ]; then break; fi; ` +
	`n=$((n+1)); [ "$n" -lt 5 ] || { echo "the install lock $F keeps being replaced; refusing to install" >&2; exit 1; }; ` +
	`exec 9>&-; done; `

// uploadScript is the remote script that stores stdin as the agent binary. The
// temporary name is unique per install (two concurrent installs of one agent
// must not interleave their bytes) and is removed if the script fails.
func uploadScript(dir string) string {
	var r [8]byte
	rand.Read(r[:]) // never returns an error since Go 1.24 (it aborts the program instead)
	part := dir[:len(dir)-1] + "/offload.part-" + hex.EncodeToString(r[:]) + `"`
	return "set -e; mkdir -p " + dir + "; trap 'rm -f " + part + "' EXIT; cat > " + part +
		"; chmod 755 " + part + "; mv " + part + " " + dir + "/offload"
}

// DevAgentName names an uploaded development binary by content.
func DevAgentName(binary string) (string, error) {
	h, _, err := tree.HashFile(binary)
	// On failure h is empty and the name is only "dev-"; callers read err first.
	return "dev-" + h[:min(len(h), 12)], err
}
