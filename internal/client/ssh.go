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
	"strings"
	"sync"
	"time"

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
	// A child of ssh (a ProxyCommand) can keep stderr open after ssh is gone.
	cmd.WaitDelay = 5 * time.Second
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
	args := append(s.base(), "--", s.Host, wrapPosix(script))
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
	return "set -e; ( umask 077; mkdir -p " + dir + ` ); B="$HOME/.cache/offload"; ` + installLock +
		sdkScript(goVersion) +
		"GOBIN=" + dir + ` GOTOOLCHAIN=local GOENV=off GOMODCACHE="$B/gomod" GOCACHE="$B/gocache" GOPATH="$B/gopath" ` +
		`"$HOME/sdk/go` + goVersion + `/bin/go" install github.com/go-fleettools/offload/cmd/offload@` + agent + ` 9>&-`
	// 9>&-: the go command and the daemons it starts must not inherit the lock
	// descriptor; the shell keeps it, so the lock is held until the script ends.
}

// sdkScript makes sure ~/sdk/go<ver> exists, still under the install lock. An
// SDK already there is used as it is. A missing one is fetched by the host's
// own go command through its toolchain mechanism (GOTOOLCHAIN=go<ver>, the
// toolchain module comes from the default proxy and is verified against the
// checksum database), then copied to ~/sdk/go<ver> through a temporary name and
// renamed, so a failed copy never leaves a half SDK that GoRoot would accept.
// It needs a host go of 1.21 or later; the message says so. The copy keeps the
// SDK outside the module cache, whose trim must not be able to remove it.
func sdkScript(goVersion string) string {
	s := `"$HOME/sdk/go` + goVersion + `"`
	return `S=` + s + `; if [ ! -x "$S/bin/go" ]; then ` +
		`echo "offload: installing go` + goVersion + ` into $S" >&2; ` +
		`T=$(GOTOOLCHAIN=go` + goVersion + ` GOENV=off GOFLAGS= GOMODCACHE="$B/gomod" GOCACHE="$B/gocache" GOPATH="$B/gopath" go env GOROOT 9>&-) || ` +
		`{ echo "could not fetch go` + goVersion + ` with the host's go command (go 1.21 or later is needed on the host, with access to the Go module proxy); install it by hand at $S" >&2; exit 1; }; ` +
		`[ -x "$T/bin/go" ] || { echo "the toolchain fetched for go` + goVersion + ` has no bin/go under $T; refusing to install" >&2; exit 1; }; ` +
		`V=$(head -n 1 "$T/VERSION" 2>/dev/null) || V=; ` +
		`[ "$V" = "go` + goVersion + `" ] || { echo "the host's go ignored GOTOOLCHAIN (go 1.21 or later is needed) and gave a toolchain that is $V, not go` + goVersion + `; refusing to install it as $S" >&2; exit 1; }; ` +
		`mkdir -p "$HOME/sdk" && rm -rf "$S.part.$$" && cp -R "$T" "$S.part.$$" && chmod -R u+w "$S.part.$$" && mv "$S.part.$$" "$S" || ` +
		`{ chmod -R u+w "$S.part.$$" 2>/dev/null; rm -rf "$S.part.$$"; echo "could not copy the go` + goVersion + ` toolchain to $S" >&2; exit 1; }; fi; `
}

// installLock is the start of the remote script of a build-on-the-host
// install. `go install` reads and writes the agent's module cache, which the
// agent's own cache trim cuts only while it holds every core lock and
// install.lock (internal/agent whileIdle, which skips when install.lock is
// held). Taking the same flock here means a trim never runs under an install,
// and an install waits (at most ten minutes) for a trim that already started.
// A host without flock(1), or whose flock(1) has no -w (BusyBox's), refuses
// the install rather than running unlocked: BusyBox's flock fails at once on -w,
// which the message names as one cause next to a real 600 s timeout (no probe:
// a probe on a shared file could be held by another account and blame BusyBox
// wrongly). A failure of the wait is an error: the script says so on stderr
// (which the client prints) and exits 1, it never goes on to install unlocked or fails silently.
//
// The script NEVER repairs a lock: it never renames, truncates, chmods or
// removes an existing path. It creates the directory (mkdir -p under umask 077,
// so 0700) and the lock file only when absent (`: <>` creates without
// truncating and opens read-write, which flock(2) needs over NFSv4), then
// JUDGES them with one POSIX find each (-prune: the path itself, links not
// followed). The directory must be a real directory owned by the caller
// (id -u) that neither group nor others can write: 0755, setgid or an ACL are
// accepted, because v0.2.1 left 0755 and an upgrade must not lock out. The file
// must be a regular file with one link owned by the caller. The agent
// (internal/agent CheckLocksDir, safeOpen) applies the same predicate, so a trim
// and an install lock the same inode or neither runs. A refusal names chmod
// go-w for a writable directory and never advises removing the directory (it
// holds the live lock files).
//
// Between the check and the open another process of the SAME uid can swap the
// file. The script therefore judges the OPENED descriptor too (find -L
// /dev/fd/9: regular, one link, owned by the caller; the path is still a
// regular file; `-ef` says both are one file) and refuses what is not, before
// it locks. A FIFO swapped in is not blocked on: the open is tried only after
// the path was found regular. A dangling symlink swapped in IS followed by the
// open (`<>` creates), so an empty file can appear wherever that link points;
// the script then refuses but does not undo it. Only a process of the same uid
// (or of the caller's private group, see CheckLocksDir) can make that swap, which
// is not a boundary here. Every step tests its own status; the script does not rely on set -e. It runs
// as `sh -c` whatever the login shell is (wrapPosix). A /bin/sh that closes
// descriptor 9 when it runs another program (mksh) would hide it from find and
// flock, so both run with `9<&9`, which keeps it open for that command. The
// open of the lock can still create a file where a swapped dangling symlink
// points (`<>` creates), so only the check after the open is a guarantee, not the
// absence of that file. A test rewrites each guard away (installlock_test.go, mutants)
// and requires a scenario to catch it, under every login shell.
const installLock = `L="$B/locks"; F="$L/install.lock"; ` +
	`command -v flock >/dev/null || { echo "flock(1) is needed on the host to install the agent" >&2; exit 1; }; ` +
	`U=$(id -u) || { echo "id(1) failed; refusing to install" >&2; exit 1; }; ` +
	`G=$(id -g) || { echo "id(1) failed; refusing to install" >&2; exit 1; }; ` +
	`( umask 077; mkdir -p "$L" ) || { echo "could not create $L; if something else is there, move it aside while no offload run or install is live, then install again" >&2; exit 1; }; ` +
	`D=$(find "$L" -prune -type d -user "$U" ! -perm -002 "(" ! -perm -020 -o -group "$G" ")") || { echo "find(1) with -type, -perm and -user is needed on the host to check the install lock; refusing to install" >&2; exit 1; }; ` +
	`[ -n "$D" ] || { echo "$L is not a real directory owned by you, or group or others can write to it: if it is writable, run chmod go-w $L (never remove it, it holds the live lock files); if it is a symlink, a file or another user's, move it aside while no offload run or install is live; then install again" >&2; exit 1; }; ` +
	`NR=$(find "$F" -prune ! -type f 2>/dev/null) || NR=; ` +
	`[ -n "$NR" ] || ( umask 077; : <>"$F" ) 2>/dev/null || :; ` +
	`J=$(find "$F" -prune -type f -links 1 -user "$U") || { echo "find(1) failed on the install lock $F; refusing to install" >&2; exit 1; }; ` +
	`[ -n "$J" ] || { echo "the install lock $F is not a regular file with one link owned by you (a symlink, a FIFO, a directory, a hard link, another user's file or missing): move it aside while no offload run or install is live, then install again" >&2; exit 1; }; ` +
	`( : <>"$F" ) 2>/dev/null || { echo "could not open the install lock $F read-write; refusing to install" >&2; exit 1; }; ` +
	`exec 9<>"$F"; ` +
	`K=$(9<&9 find -L /dev/fd/9 -prune -type f -links 1 -user "$U") || K=; ` +
	`P=$(find "$F" -prune -type f 2>/dev/null) || P=; ` +
	`[ -n "$K" ] && [ -n "$P" ] && [ "$F" -ef /dev/fd/9 ] || { echo "the file opened as the install lock $F is not a regular file with one link owned by you (it was swapped after the check); refusing to install" >&2; exit 1; }; ` +
	`9<&9 flock -w 600 9 || { echo "could not take the agent's install lock ($F): another install or a cache trim holds it for over 600 seconds, or the host's flock(1) does not support -w (BusyBox's does not); try again" >&2; exit 1; }; `

// shQuote quotes s as one POSIX word (also for fish and tcsh).
func shQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// wrapPosix makes a script independent of the user's login shell: ssh hands the
// command to that shell, which only has to run `exec sh -c '<script>'`, a
// command line that fish, tcsh, csh, bash, zsh, dash and ksh all read the same.
func wrapPosix(script string) string { return "exec sh -c " + shQuote(script) }

// uploadScript is the remote script that stores stdin as the agent binary. The
// temporary name is unique per install (two concurrent installs of one agent
// must not interleave their bytes) and is removed if the script fails.
func uploadScript(dir string) string {
	var r [8]byte
	rand.Read(r[:]) // never returns an error since Go 1.24 (it aborts the program instead)
	part := dir[:len(dir)-1] + "/offload.part-" + hex.EncodeToString(r[:]) + `"`
	return "set -e; ( umask 077; mkdir -p " + dir + " ); trap 'rm -f " + part + "' EXIT; cat > " + part +
		"; chmod 755 " + part + "; mv " + part + " " + dir + "/offload"
}

// DevAgentName names an uploaded development binary by content.
func DevAgentName(binary string) (string, error) {
	h, _, err := tree.HashFile(binary)
	// On failure h is empty and the name is only "dev-"; callers read err first.
	return "dev-" + h[:min(len(h), 12)], err
}
