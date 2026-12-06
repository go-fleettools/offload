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
// exactly as it is sent (a test runs it as built). Its `set -e` stops the
// mkdir of the install directory and the go install; the install lock tests
// every one of its own steps.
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
// A host without flock(1), or whose flock(1) has no -w (BusyBox's), refuses
// the install rather than running unlocked: a probe `flock -w 1 $L true` on the
// directory tells them apart from a real timeout, and the message says which.
// A wait that expires is an error too: the script says so on stderr (which the
// client prints) and exits 1, it never goes on to install unlocked or fails
// silently.
//
// The script NEVER repairs a lock: it never renames, truncates, chmods or
// removes an existing path (a check followed by a mv cannot be made atomic in
// sh, and two installs that both repaired a bad file each ended up holding
// their own inode). It creates the directory (mkdir -p under umask 077, so
// 0700) and the lock file only when absent, the file with noclobber (set -C:
// O_EXCL, so a concurrent creator or a file that appeared is never truncated),
// then JUDGES them with one POSIX find each (-prune: the path itself, links
// not followed): the directory must be a real directory of mode 0700 owned by
// the caller (id -u), the file a regular file with one link owned by the caller.
// A symlink, a FIFO, a directory, a hard-linked or foreign file, a wrong mode,
// or any command that fails (id, find, the flock probe, the open, the flock)
// REFUSES the install with exit 1, naming the path and saying to remove it by
// hand. The agent (internal/agent safeOpen) refuses the same files, so a trim
// and an install lock the same inode or neither runs. Nobody replaces the
// file: it lives in a directory only its owner can write. Every step tests its
// own status; the script does not rely on set -e. A test rewrites each guard
// away (installlock_test.go, mutants) and requires a scenario to catch it.
const installLock = `L="$B/locks"; F="$L/install.lock"; ` +
	`command -v flock >/dev/null || { echo "flock(1) is needed on the host to install the agent" >&2; exit 1; }; ` +
	`U=$(id -u) || { echo "id(1) failed; refusing to install" >&2; exit 1; }; ` +
	`( umask 077; mkdir -p "$L" ) || { echo "could not create $L; if something else is there, remove it by hand, then install again" >&2; exit 1; }; ` +
	`D=$(find "$L" -prune -type d -perm 700 -user "$U") || { echo "find(1) with -type, -perm and -user is needed on the host to check the install lock; refusing to install" >&2; exit 1; }; ` +
	`[ -n "$D" ] || { echo "$L is not a directory of mode 0700 owned by you (a symlink, a file or another mode); remove it by hand, then install again" >&2; exit 1; }; ` +
	`flock -w 1 "$L" true || { echo "flock -w failed on $L: the host's flock(1) must support -w (BusyBox's does not); refusing to install" >&2; exit 1; }; ` +
	`NR=$(find "$F" -prune ! -type f 2>/dev/null) || NR=; ` +
	`[ -n "$NR" ] || ( umask 077; set -C; : > "$F" ) 2>/dev/null || :; ` +
	`J=$(find "$F" -prune -type f -links 1 -user "$U") || { echo "find(1) failed on the install lock $F; refusing to install" >&2; exit 1; }; ` +
	`[ -n "$J" ] || { echo "the install lock $F is not a regular file with one link owned by you (a symlink, a FIFO, a directory, a hard link, another user's file or missing); remove it by hand, then install again" >&2; exit 1; }; ` +
	`( : <"$F" ) 2>/dev/null || { echo "could not open the install lock $F; refusing to install" >&2; exit 1; }; ` +
	`exec 9<"$F"; ` +
	`flock -w 600 9 || { echo "could not take the agent's install lock ($F) within 600 seconds: another install or a cache trim holds it; try again" >&2; exit 1; }; `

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
