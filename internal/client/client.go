// Package client is the local half of offload: it packs the working tree,
// speaks the wire protocol to the agent over a Transport and returns go's exit
// status. It never falls back to running locally.
package client

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/go-fleettools/offload/internal/tree"
	"github.com/go-fleettools/offload/internal/wire"
)

// Transport starts one agent. For ssh it runs the fixed remote command; tests
// run the agent in-process.
type Transport interface {
	Start(ctx context.Context) (stdin io.WriteCloser, stdout io.Reader, wait func() error, err error)
}

// Error is a failure with an exit code of offload's own (see wire.Code*).
type Error struct {
	Code int
	Msg  string
}

func (e *Error) Error() string { return e.Msg }

// Extra is a file outside the module tree to ship, placed at .offload-bin/<Name>.
type Extra struct{ Name, Abs string }

// Request describes one offloaded run.
type Request struct {
	Op        string
	Args      []string
	Env       map[string]string
	Dir       string // local working directory, inside a module
	Go        string
	Cores     int
	WaitSec   int
	MaxLoad   float64
	MaxOutput int64
	Avoid     []int
	MinFree   int64   // bytes the host must have free; 0 = the agent's default, <0 = no check
	Binary    *Extra  // exec: the test binary
	Extras    []Extra // more files shipped under .offload-bin/, no argument added
	NoTree    bool    // ship no module tree (and need no module)
	WithGit   bool    // also ship a minimal .git so git can name the tracked files (see tree.CollectGit)
	BuildOut  string  // build: where to put the binaries ("" = discard)
	Stdout    io.Writer
	Stderr    io.Writer
	Verbose   bool
}

// Result is a finished run.
type Result struct {
	Code int
	Exit wire.Exit
}

// absPath is filepath.Abs; tests replace it to reach its failure.
var absPath = filepath.Abs

// collectGit is tree.CollectGit; tests replace it to reach its failure, which
// a real checkout reaches only with an index that is over the limit or is not a
// regular file (those are asserted in internal/tree).
var collectGit = tree.CollectGit

// Run executes req and returns the remote exit status.
func Run(ctx context.Context, tr Transport, req Request) (*Result, error) {
	var root, cwd string
	var srcs []tree.Source
	var warns []string
	if req.Op != "status" && !req.NoTree { // status needs no tree
		dir, err := absPath(req.Dir)
		if err != nil {
			return nil, err
		}
		if root, err = tree.FindModuleRoot(dir); err != nil {
			return nil, &Error{wire.CodeUsage, err.Error()}
		}
		// root is an ancestor of dir, so Rel cannot fail.
		rel, _ := filepath.Rel(root, dir)
		if cwd = filepath.ToSlash(rel); cwd == "." {
			cwd = ""
		}
		if srcs, warns, err = tree.Collect(root); err != nil {
			return nil, &Error{wire.CodeRefused, err.Error()}
		}
		if req.WithGit {
			gitSrcs, err := collectGit(root)
			if err != nil {
				return nil, &Error{wire.CodeRefused, err.Error()}
			}
			srcs = append(srcs, gitSrcs...)
		}
	}
	for _, w := range warns {
		fmt.Fprintf(req.Stderr, "offload: %s\n", w)
	}
	byHash := map[string]blob{}
	manifest := make([]wire.Entry, 0, len(srcs)+1)
	for _, s := range srcs {
		manifest = append(manifest, s.Entry)
		// A file still on disk is named by its absolute path, as every message
		// about it was before; only a carried one is named by its tree path.
		name := s.Abs
		if name == "" {
			name = s.Entry.Path
		}
		byHash[s.Entry.Hash] = blob{name: name, abs: s.Abs, data: s.Data}
	}
	h := wire.Hello{
		Version: wire.Version, Op: req.Op, Args: req.Args, Env: req.Env, Cwd: cwd, Go: req.Go,
		Cores: req.Cores, WaitSec: req.WaitSec, MaxLoad: req.MaxLoad, MaxOutput: req.MaxOutput,
		Avoid: req.Avoid, MinFree: req.MinFree, BuildOut: req.BuildOut != "",
	}
	if req.Binary != nil {
		hash, size, err := tree.HashFile(req.Binary.Abs)
		if err != nil {
			return nil, &Error{wire.CodeUsage, err.Error()}
		}
		// ValidateManifest below refuses a Name that makes a bad path.
		p := ".offload-bin/" + req.Binary.Name
		manifest = append(manifest, wire.Entry{Path: p, Mode: 0o755, Size: size, Hash: hash})
		byHash[hash] = blob{name: req.Binary.Abs, abs: req.Binary.Abs}
		h.Args = append([]string{p}, req.Args...)
	}
	for _, x := range req.Extras {
		hash, size, err := tree.HashFile(x.Abs)
		if err != nil {
			return nil, &Error{wire.CodeUsage, err.Error()}
		}
		manifest = append(manifest, wire.Entry{Path: ".offload-bin/" + x.Name, Mode: 0o755, Size: size, Hash: hash})
		byHash[hash] = blob{name: x.Abs, abs: x.Abs}
	}
	h.Manifest = manifest
	if err := tree.ValidateManifest(manifest); err != nil {
		return nil, &Error{wire.CodeRefused, err.Error()}
	}

	stdin, stdout, wait, err := tr.Start(ctx)
	if err != nil {
		return nil, err
	}
	res, runErr := converse(ctx, stdin, stdout, &h, byHash, root, &req)
	_ = stdin.Close()
	// converse returns a result or an error, never neither, so the process's own
	// exit status adds nothing: it is only reaped.
	waitBounded(wait, 15*time.Second)
	if runErr != nil {
		return nil, runErr
	}
	return res, nil
}

// waitBounded reaps the transport's process, giving up after d.
func waitBounded(wait func() error, d time.Duration) {
	done := make(chan struct{})
	go func() {
		_ = wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(d):
	}
}

// blob is where one manifest entry's bytes come from: a file still on disk
// (abs), or bytes read and hashed when the manifest was built (data), for an
// entry whose source cannot be read twice. name is what a message calls it.
type blob struct {
	name string
	abs  string
	data []byte
}

// read returns the bytes to send. An inline blob was hashed over these very
// bytes, so the check at the call site can only pass for it; that is the point
// of carrying them.
func (b blob) read() ([]byte, error) {
	if b.abs == "" {
		return b.data, nil
	}
	return os.ReadFile(b.abs)
}

func converse(ctx context.Context, stdin io.Writer, stdout io.Reader, h *wire.Hello, byHash map[string]blob, root string, req *Request) (*Result, error) {
	proto := func(format string, a ...any) error {
		return &Error{wire.CodeProtocol, fmt.Sprintf(format, a...)}
	}
	t, p, err := wire.ReadFrame(stdout, 1<<20)
	if err != nil {
		return nil, startFailure(err)
	}
	if t != wire.TReady {
		return nil, proto("agent greeted with frame %q", byte(t))
	}
	var ready wire.Ready
	if err := wire.DecodeJSON(p, &ready); err != nil {
		return nil, proto("bad greeting: %v", err)
	}
	if ready.Version != wire.Version {
		return nil, proto("agent speaks protocol %d, this client %d", ready.Version, wire.Version)
	}
	if req.Verbose {
		fmt.Fprintf(req.Stderr, "offload: agent %s, load %.2f\n", clean(ready.Build), ready.Load1)
	}
	if err := wire.WriteJSON(stdin, wire.THello, h); err != nil {
		return nil, proto("sending the request: %v", err)
	}

	// Cancellation: tell the agent, then stop reading.
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-ctx.Done():
			_ = wire.WriteFrame(stdin, wire.TCancel, nil)
		case <-stop:
		}
	}()

	t, p, err = wire.ReadFrame(stdout, maxControl)
	if err != nil {
		return nil, proto("waiting for the upload request: %v", err)
	}
	if t == wire.TRefuse {
		return nil, refusal(p)
	}
	if t == wire.TExit && h.Op == "status" {
		var x wire.Exit
		if err := wire.DecodeJSON(p, &x); err != nil {
			return nil, proto("bad status frame: %v", err)
		}
		fmt.Fprint(req.Stdout, clean(x.Status))
		return &Result{Code: x.Code, Exit: x}, nil
	}
	if t != wire.TNeed {
		return nil, proto("expected the upload request, got frame %q", byte(t))
	}
	var need wire.Need
	if err := wire.DecodeJSON(p, &need); err != nil {
		return nil, proto("bad upload request: %v", err)
	}
	sent := make(map[string]bool, len(need.Hashes))
	for _, hash := range need.Hashes {
		if sent[hash] {
			return nil, proto("agent asked for the same blob twice")
		}
		sent[hash] = true
		b, ok := byHash[hash]
		if !ok {
			return nil, proto("agent asked for a blob we never listed")
		}
		// abs is what a message calls this blob: the file's absolute path while
		// it is still on disk, as every message here said before. A carried blob
		// has no path on disk, so its path in the tree stands in.
		abs := b.name
		data, err := b.read()
		if err != nil {
			return nil, &Error{wire.CodeRefused, err.Error()}
		}
		// byHash keys are the lower-case hex sha256 the tree computed, so the
		// digest of the bytes read now is the raw hash to send.
		sum := sha256.Sum256(data)
		if hex.EncodeToString(sum[:]) != hash {
			return nil, &Error{wire.CodeRefused, fmt.Sprintf("%s changed while it was being sent; rerun", abs)}
		}
		if err := wire.WriteFrame(stdin, wire.TBlob, append(sum[:], data...)); err != nil {
			return nil, proto("uploading %s: %v", abs, err)
		}
	}
	if err := wire.WriteFrame(stdin, wire.TEnd, nil); err != nil {
		return nil, proto("uploading: %v", err)
	}

	art := newArtifactSink(h, root, req)
	defer art.abort()
	for {
		t, p, err := wire.ReadFrame(stdout, wire.MaxFrame)
		if err != nil {
			return nil, proto("the agent stream broke: %v", err)
		}
		switch t {
		case wire.TStdout:
			_, _ = req.Stdout.Write(p)
		case wire.TStderr:
			_, _ = req.Stderr.Write(p)
		case wire.TArtifact:
			art.write(p)
		case wire.TArtifactEnd:
			art.end()
		case wire.TRefuse:
			return nil, refusal(p)
		case wire.TExit:
			var x wire.Exit
			if err := wire.DecodeJSON(p, &x); err != nil {
				return nil, proto("bad exit frame: %v", err)
			}
			if err := art.finish(x.Code); err != nil {
				fmt.Fprintf(req.Stderr, "offload: results: %s\n", clean(err.Error()))
				if x.Code == 0 {
					x.Code = wire.CodeRefused
				}
			}
			if x.Msg != "" {
				fmt.Fprintf(req.Stderr, "offload: %s\n", clean(x.Msg))
			}
			if req.Verbose {
				fmt.Fprintf(req.Stderr, "offload: cpus %v, queued %dms, ran %dms\n", x.Cores, x.QueuedMs, x.RunMs)
			}
			if x.Status != "" {
				fmt.Fprint(req.Stdout, clean(x.Status))
			}
			return &Result{Code: x.Code, Exit: x}, nil
		default:
			return nil, proto("unexpected frame %q", byte(t))
		}
	}
}

const maxControl = 16 << 20

func refusal(p []byte) error {
	var r wire.Refuse
	if err := wire.DecodeJSON(p, &r); err != nil {
		return &Error{wire.CodeProtocol, "bad refusal frame"}
	}
	return &Error{r.Code, clean(r.Msg)}
}

// ErrNotInstalled and ErrUnreachable classify a transport that died before the
// agent greeted.
var (
	ErrNotInstalled = errors.New("agent not installed")
	ErrUnreachable  = errors.New("host unreachable")
)

func startFailure(err error) error {
	var te *TransportError
	if errors.As(err, &te) {
		return te
	}
	var ce *Error
	if errors.As(err, &ce) {
		return ce
	}
	return &Error{wire.CodeUnreachable, "the agent did not start: " + err.Error()}
}

// TransportError is returned by a transport's stdout reader when the process
// ended before sending anything.
type TransportError struct {
	Kind error
	Msg  string
}

func (e *TransportError) Error() string { return e.Msg }
func (e *TransportError) Unwrap() error { return e.Kind }
