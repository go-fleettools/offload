// Not built on windows: these tests fake ssh and the agent with POSIX shell
// scripts and file modes, and the agent they drive is a stub on windows.

//go:build !windows

package client

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-fleettools/offload/internal/wire"
)

// Every refusal in client is asserted on both sides: the input that trips it
// (code and message) and the nearest input that does not.

func wantErr(t *testing.T, err error, code int, sub string) {
	t.Helper()
	var ce *Error
	if !errors.As(err, &ce) || ce.Code != code || !strings.Contains(ce.Msg, sub) {
		t.Errorf("want code %d containing %q, got %v", code, sub, err)
	}
}

// scripted is a Transport whose agent is a function over the two pipes.
type scripted func(in *io.PipeReader, out *io.PipeWriter)

func (s scripted) Start(context.Context) (io.WriteCloser, io.Reader, func() error, error) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	done := make(chan struct{})
	go func() {
		s(inR, outW)
		_ = outW.Close()
		_ = inR.Close()
		close(done)
	}()
	return inW, outR, func() error { _ = outR.Close(); <-done; return nil }, nil
}

type failStart struct{ err error }

// Start fails, yet hands back dead pipes: a caller that ignored the error would
// fail differently instead of crashing on nil.
func (f failStart) Start(context.Context) (io.WriteCloser, io.Reader, func() error, error) {
	inR, inW := io.Pipe()
	_ = inR.Close()
	outR, outW := io.Pipe()
	_ = outW.Close()
	return inW, outR, func() error { return nil }, f.err
}

func greet(out io.Writer) {
	_ = wire.WriteJSON(out, wire.TReady, wire.Ready{Version: wire.Version, Build: "b", Load1: 0.5})
}

// conv is the agent's side of one conversation.
type conv struct {
	in  *io.PipeReader
	out *io.PipeWriter
	dir string
	h   wire.Hello
}

func (c *conv) hello() {
	greet(c.out)
	_, p, err := wire.ReadFrame(c.in, maxControl)
	if err == nil {
		err = wire.DecodeJSON(p, &c.h)
	}
	if err != nil {
		panic(err)
	}
}

func (c *conv) hashOf(path string) string {
	for _, e := range c.h.Manifest {
		if e.Path == path {
			return e.Hash
		}
	}
	panic("not in the manifest: " + path)
}

func (c *conv) allHashes() []string {
	var hs []string
	for _, e := range c.h.Manifest {
		hs = append(hs, e.Hash)
	}
	return hs
}

func (c *conv) need(hs ...string) { _ = wire.WriteJSON(c.out, wire.TNeed, wire.Need{Hashes: hs}) }

// uploaded answers the upload request with nothing and waits for the end.
func (c *conv) uploaded() {
	c.hello()
	c.need()
	for {
		t, _, err := wire.ReadFrame(c.in, wire.MaxFrame)
		if err != nil || t == wire.TEnd {
			return
		}
	}
}

func (c *conv) send(t wire.Type, v any) { _ = wire.WriteJSON(c.out, t, v) }

var simple = map[string]string{"go.mod": goMod, "a.go": "package m\n"}

func play(t *testing.T, mut func(*Request), files map[string]string, s func(*conv)) (*Result, error, *bytes.Buffer, *bytes.Buffer, string) {
	t.Helper()
	dir := module(t, files)
	r, so, se := req("test", dir, "1.27.4", ".")
	if mut != nil {
		mut(&r)
	}
	tr := scripted(func(in *io.PipeReader, out *io.PipeWriter) { s(&conv{in: in, out: out, dir: dir}) })
	res, err := Run(context.Background(), tr, r)
	return res, err, so, se, dir
}

func TestConverseRefusals(t *testing.T) {
	bad := func(cc *conv) { cc.hello(); _ = wire.WriteFrame(cc.out, wire.TNeed, []byte("{")) }
	cases := []struct {
		name   string
		script func(*conv)
		code   int
		sub    string
	}{
		{"agent dies silently", func(*conv) {}, wire.CodeUnreachable, "the agent did not start"},
		{"other frame first", func(c *conv) { _ = wire.WriteFrame(c.out, wire.TStdout, nil) }, wire.CodeProtocol, "agent greeted with frame"},
		{"bad greeting", func(c *conv) { _ = wire.WriteFrame(c.out, wire.TReady, []byte("{")) }, wire.CodeProtocol, "bad greeting"},
		{"version mismatch", func(c *conv) {
			_ = wire.WriteJSON(c.out, wire.TReady, wire.Ready{Version: wire.Version + 1})
		}, wire.CodeProtocol, "agent speaks protocol"},
		{"hello cannot be sent", func(c *conv) { greet(c.out); _ = c.in.Close() }, wire.CodeProtocol, "sending the request"},
		{"no upload request", func(c *conv) { c.hello() }, wire.CodeProtocol, "waiting for the upload request"},
		{"refused", func(c *conv) {
			c.hello()
			c.send(wire.TRefuse, wire.Refuse{Code: wire.CodeBusy, Msg: "busy now"})
		}, wire.CodeBusy, "busy now"},
		{"refusal is garbage", func(c *conv) { c.hello(); _ = wire.WriteFrame(c.out, wire.TRefuse, []byte("{")) }, wire.CodeProtocol, "bad refusal frame"},
		{"stdout instead of need", func(c *conv) { c.hello(); _ = wire.WriteFrame(c.out, wire.TStdout, nil) }, wire.CodeProtocol, "expected the upload request"},
		{"exit instead of need", func(c *conv) { c.hello(); c.send(wire.TExit, wire.Exit{}) }, wire.CodeProtocol, "expected the upload request"},
		{"bad need", bad, wire.CodeProtocol, "bad upload request"},
		{"hash never listed", func(c *conv) { c.hello(); c.need("00") }, wire.CodeProtocol, "never listed"},
		{"hash asked twice", func(c *conv) {
			c.hello()
			h := c.hashOf("a.go")
			c.need(h, h)
			for {
				// Ends at TEnd too: a client that wrongly sends both
				// copies then reaches its End, and the test goes red
				// instead of waiting for an answer that never comes.
				if t, _, err := wire.ReadFrame(c.in, wire.MaxFrame); err != nil || t == wire.TEnd {
					return
				}
			}
		}, wire.CodeProtocol, "same blob twice"},
		{"file vanished", func(c *conv) {
			c.hello()
			_ = os.Remove(filepath.Join(c.dir, "a.go"))
			c.need(c.hashOf("a.go"))
		}, wire.CodeRefused, "a.go"}, // also asserted below not to be the "changed" refusal
		{"file changed", func(c *conv) {
			c.hello()
			_ = os.WriteFile(filepath.Join(c.dir, "a.go"), []byte("package changed\n"), 0o644)
			c.need(c.hashOf("a.go"))
		}, wire.CodeRefused, "changed while it was being sent"},
		{"blob cannot be written", func(c *conv) { c.hello(); c.need(c.allHashes()...); _ = c.in.Close() }, wire.CodeProtocol, "uploading /"},
		{"end cannot be written", func(c *conv) { c.hello(); c.need(); _ = c.in.Close() }, wire.CodeProtocol, "uploading"},
		{"stream breaks", func(c *conv) { c.uploaded() }, wire.CodeProtocol, "the agent stream broke"},
		{"bad exit", func(c *conv) { c.uploaded(); _ = wire.WriteFrame(c.out, wire.TExit, []byte("{")) }, wire.CodeProtocol, "bad exit frame"},
		{"refused mid-stream", func(c *conv) {
			c.uploaded()
			c.send(wire.TRefuse, wire.Refuse{Code: wire.CodeRefused, Msg: "no more"})
		}, wire.CodeRefused, "no more"},
		{"unexpected frame", func(c *conv) { c.uploaded(); c.send(wire.TNeed, wire.Need{}) }, wire.CodeProtocol, "unexpected frame"},
	}
	for _, c := range cases {
		res, err, _, _, _ := play(t, nil, simple, c.script)
		if res != nil {
			t.Errorf("%s: a result came with the failure", c.name)
		}
		t.Run(c.name, func(t *testing.T) { wantErr(t, err, c.code, c.sub) })
	}
}

func TestConverseTransportErrorsPassThrough(t *testing.T) {
	_, err, _, _, _ := play(t, nil, simple, func(c *conv) {
		c.out.CloseWithError(&TransportError{ErrNotInstalled, "not here"})
	})
	var te *TransportError
	if !errors.As(err, &te) || !errors.Is(err, ErrNotInstalled) || err.Error() != "not here" {
		t.Errorf("%v", err)
	}
	_, err, _, _, _ = play(t, nil, simple, func(c *conv) { c.out.CloseWithError(&Error{wire.CodeSetup, "set up first"}) })
	wantErr(t, err, wire.CodeSetup, "set up first")
	if strings.Contains(err.Error(), "did not start") {
		t.Errorf("an Error was wrapped: %v", err)
	}
	_, err, _, _, _ = play(t, nil, simple, func(c *conv) { c.out.CloseWithError(errors.New("plain")) })
	wantErr(t, err, wire.CodeUnreachable, "the agent did not start: plain")
}

func TestRunStreamOutput(t *testing.T) {
	exit := func(x wire.Exit) func(*conv) {
		return func(c *conv) {
			c.uploaded()
			_ = wire.WriteFrame(c.out, wire.TStdout, []byte("out;"))
			_ = wire.WriteFrame(c.out, wire.TStderr, []byte("err;"))
			c.send(wire.TExit, x)
		}
	}
	res, err, so, se, _ := play(t, nil, simple, exit(wire.Exit{Code: 3}))
	if err != nil || res.Code != 3 || res.Exit.Code != 3 {
		t.Fatalf("%v %+v", err, res)
	}
	if so.String() != "out;" || se.String() != "err;" {
		t.Errorf("a plain exit printed more than the streams: %q %q", so, se)
	}
	res, err, so, se, _ = play(t, func(r *Request) { r.Verbose = true }, simple, exit(wire.Exit{Msg: "note", Status: "STAT", Cores: []int{1, 2}, QueuedMs: 7, RunMs: 9}))
	if err != nil || res.Code != 0 {
		t.Fatalf("%v %+v", err, res)
	}
	if so.String() != "out;STAT" {
		t.Errorf("stdout %q", so)
	}
	for _, want := range []string{"err;", "offload: note\n", "offload: cpus [1 2], queued 7ms, ran 9ms\n", "offload: agent b, load 0.50\n"} {
		if !strings.Contains(se.String(), want) {
			t.Errorf("stderr lacks %q: %q", want, se)
		}
	}
}

func TestRunResultsNotAskedFor(t *testing.T) {
	send := func(code int) func(*conv) {
		return func(c *conv) {
			c.uploaded()
			_ = wire.WriteFrame(c.out, wire.TArtifact, []byte("junk"))
			_ = wire.WriteFrame(c.out, wire.TArtifactEnd, nil)
			c.send(wire.TExit, wire.Exit{Code: code})
		}
	}
	res, err, _, se, _ := play(t, nil, simple, send(0))
	if err != nil || res.Code != wire.CodeRefused || !strings.Contains(se.String(), "offload: results: the agent sent results this request did not ask for") {
		t.Errorf("%v %+v %q", err, res, se)
	}
	res, err, _, se, _ = play(t, nil, simple, send(3))
	if err != nil || res.Code != 3 || !strings.Contains(se.String(), "results:") {
		t.Errorf("%v %+v %q", err, res, se)
	}
}

func TestRunStatusFrames(t *testing.T) {
	r, so, _ := req("status", "", "1.27.4")
	res, err := Run(context.Background(), scripted(func(in *io.PipeReader, out *io.PipeWriter) {
		c := &conv{in: in, out: out}
		c.hello()
		c.send(wire.TExit, wire.Exit{Code: 4, Status: "all well"})
	}), r)
	if err != nil || res.Code != 4 || so.String() != "all well" {
		t.Errorf("%v %+v %q", err, res, so)
	}
	r, _, _ = req("status", "", "1.27.4")
	_, err = Run(context.Background(), scripted(func(in *io.PipeReader, out *io.PipeWriter) {
		c := &conv{in: in, out: out}
		c.hello()
		_ = wire.WriteFrame(out, wire.TExit, []byte("{"))
	}), r)
	wantErr(t, err, wire.CodeProtocol, "bad status frame")
	// status sends no tree: the hello lists no files.
	r, _, _ = req("status", "", "1.27.4")
	var seen wire.Hello
	_, _ = Run(context.Background(), scripted(func(in *io.PipeReader, out *io.PipeWriter) {
		c := &conv{in: in, out: out}
		c.hello()
		seen = c.h
	}), r)
	if seen.Op != "status" || len(seen.Manifest) != 0 || seen.Cwd != "" {
		t.Errorf("%+v", seen)
	}
}

const esc = "\x1b\x07\u009b\r" // control characters only, so cleaning leaves exactly the prefix and the text

func TestAgentTextHasNoControlCharacters(t *testing.T) {
	dirty := func(s string) string { return "x" + esc + s }
	bare := func(t *testing.T, what string, bs ...*bytes.Buffer) {
		t.Helper()
		for _, b := range bs {
			if strings.ContainsFunc(b.String(), isControl) {
				t.Errorf("%s: a control character reached the terminal: %q", what, b)
			}
		}
	}
	// the greeting, the exit message and status, and a results error
	res, err, so, se, _ := play(t, func(r *Request) { r.Verbose = true }, simple, func(c *conv) {
		_ = wire.WriteJSON(c.out, wire.TReady, wire.Ready{Version: wire.Version, Build: dirty("build")})
		_, _, _ = wire.ReadFrame(c.in, maxControl)
		c.need()
		for {
			if t, _, err := wire.ReadFrame(c.in, wire.MaxFrame); err != nil || t == wire.TEnd {
				break
			}
		}
		_ = wire.WriteFrame(c.out, wire.TArtifact, []byte("junk"))
		_ = wire.WriteFrame(c.out, wire.TArtifactEnd, nil)
		c.send(wire.TExit, wire.Exit{Msg: dirty("msg"), Status: dirty("status\n")})
	})
	if err != nil || res == nil {
		t.Fatalf("%v", err)
	}
	bare(t, "run", so, se)
	for _, want := range []string{"xbuild", "xmsg", "xstatus"} {
		if !strings.Contains(so.String()+se.String(), want) {
			t.Errorf("the text itself was lost, no %q in %q %q", want, so, se)
		}
	}
	// a refusal, before and after the upload
	_, err, _, _, _ = play(t, nil, simple, func(c *conv) {
		c.hello()
		c.send(wire.TRefuse, wire.Refuse{Code: wire.CodeBusy, Msg: dirty("busy")})
	})
	if err == nil || strings.ContainsFunc(err.Error(), isControl) || !strings.Contains(err.Error(), "xbusy") {
		t.Errorf("refusal: %q", err)
	}
	// status
	r, so2, _ := req("status", "", "1.27.4")
	_, err = Run(context.Background(), scripted(func(in *io.PipeReader, out *io.PipeWriter) {
		c := &conv{in: in, out: out}
		c.hello()
		c.send(wire.TExit, wire.Exit{Status: dirty("up")})
	}), r)
	if err != nil || so2.String() != "xup" {
		t.Errorf("status: %v %q", err, so2)
	}
}

func TestRunPreparationRefusals(t *testing.T) {
	never := scripted(func(in *io.PipeReader, out *io.PipeWriter) { t.Error("the transport was started") })
	run := func(files map[string]string, mut func(dir string, r *Request)) error {
		dir := module(t, files)
		r, _, _ := req("test", dir, "1.27.4", ".")
		if mut != nil {
			mut(dir, &r)
		}
		_, err := Run(context.Background(), never, r)
		return err
	}
	wantErr(t, run(map[string]string{"go.mod": goMod, "a\nb.go": "package m\n"}, nil), wire.CodeRefused, "")
	wantErr(t, run(simple, func(dir string, r *Request) { r.Dir = t.TempDir() }), wire.CodeUsage, "")
	wantErr(t, run(simple, func(dir string, r *Request) {
		r.Binary = &Extra{Name: "x", Abs: filepath.Join(dir, "missing")}
	}), wire.CodeUsage, "missing")
	wantErr(t, run(simple, func(dir string, r *Request) {
		r.Extras = []Extra{{Name: "e", Abs: filepath.Join(dir, "absent-extra")}}
	}), wire.CodeUsage, "absent-extra")
	bin := filepath.Join(t.TempDir(), "bin")
	_ = os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755)
	for _, name := range []string{"", "../x", "a//b", "a\\b"} {
		wantErr(t, run(simple, func(dir string, r *Request) { r.Binary = &Extra{Name: name, Abs: bin} }), wire.CodeRefused, "")
	}
	dup := map[string]string{"go.mod": goMod, ".offload-bin/x": "x"}
	err := run(dup, func(dir string, r *Request) { r.Binary = &Extra{Name: "x", Abs: bin} })
	wantErr(t, err, wire.CodeRefused, "")

	// absPath failing is returned as it is.
	boom := errors.New("no cwd")
	old := absPath
	absPath = func(string) (string, error) { return "", boom }
	_, err = Run(context.Background(), never, Request{Op: "test", Dir: "."})
	absPath = old
	if err != boom {
		t.Errorf("%v", err)
	}

	// A transport that cannot start is returned as it is.
	start := errors.New("cannot start")
	dir := module(t, simple)
	r, _, _ := req("test", dir, "1.27.4", ".")
	if _, err := Run(context.Background(), failStart{start}, r); err != start {
		t.Errorf("%v", err)
	}
}

func TestRunHelloCarriesTheBinary(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "bin")
	body := []byte("#!/bin/sh\necho hi\n")
	_ = os.WriteFile(bin, body, 0o644)
	sum := sha256.Sum256(body)
	var got wire.Hello
	var blobs int
	_, err, _, _, _ := play(t, func(r *Request) {
		r.Op, r.Args, r.Binary = "exec", []string{"-v"}, &Extra{Name: "x", Abs: bin}
		r.BuildOut = "somewhere"
	}, simple, func(c *conv) {
		c.hello()
		got = c.h
		c.need(hex.EncodeToString(sum[:]))
		for {
			ty, p, err := wire.ReadFrame(c.in, wire.MaxFrame)
			if err != nil || ty == wire.TEnd {
				return
			}
			if ty == wire.TBlob && bytes.Equal(p[:32], sum[:]) && bytes.Equal(p[32:], body) {
				blobs++
			}
		}
	})
	wantErr(t, err, wire.CodeProtocol, "stream broke")
	if blobs != 1 {
		t.Errorf("blob sent %d times", blobs)
	}
	if len(got.Args) != 2 || got.Args[0] != ".offload-bin/x" || got.Args[1] != "-v" || !got.BuildOut || got.Cwd != "" {
		t.Errorf("%+v", got)
	}
	last := got.Manifest[len(got.Manifest)-1]
	if last.Path != ".offload-bin/x" || last.Mode != 0o755 || last.Size != int64(len(body)) || last.Hash != hex.EncodeToString(sum[:]) {
		t.Errorf("%+v", last)
	}
	// No binary, no BuildOut: neither shows in the hello.
	_, _, _, _, _ = play(t, nil, simple, func(c *conv) {
		c.hello()
		got = c.h
	})
	if got.BuildOut || len(got.Args) != 1 || got.Args[0] != "." {
		t.Errorf("%+v", got)
	}
	// Run from a subdirectory: the hello carries the relative directory.
	dir := module(t, map[string]string{"go.mod": goMod, "sub/dir/a.go": "package m\n"})
	r, _, _ := req("test", filepath.Join(dir, "sub", "dir"), "1.27.4", ".")
	_, _ = Run(context.Background(), scripted(func(in *io.PipeReader, out *io.PipeWriter) {
		c := &conv{in: in, out: out}
		c.hello()
		got = c.h
	}), r)
	if got.Cwd != "sub/dir" {
		t.Errorf("cwd %q", got.Cwd)
	}
}

func TestWaitBounded(t *testing.T) {
	ran := false
	waitBounded(func() error { ran = true; return nil }, time.Minute)
	if !ran {
		t.Error("wait not called")
	}
	release := make(chan struct{})
	t0 := time.Now()
	waitBounded(func() error { <-release; return nil }, 30*time.Millisecond)
	close(release)
	if d := time.Since(t0); d < 30*time.Millisecond || d > 5*time.Second {
		t.Errorf("gave up after %v", d)
	}
	// An error is not a reason to wait.
	t0 = time.Now()
	waitBounded(func() error { return errors.New("x") }, time.Minute)
	if time.Since(t0) > 10*time.Second {
		t.Error("waited the whole bound")
	}
}

// ---- artifacts

func tarOf(t *testing.T, files ...string) []byte {
	t.Helper()
	var b bytes.Buffer
	w := tar.NewWriter(&b)
	for _, f := range files {
		body := "x"
		if err := w.WriteHeader(&tar.Header{Name: f, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte(body))
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func sinkFor(op, root, out string) (*artifactSink, *bytes.Buffer) {
	var se bytes.Buffer
	return newArtifactSink(&wire.Hello{Op: op}, root, &Request{BuildOut: out, Stderr: &se}), &se
}

func exists(p string) bool { _, err := os.Lstat(p); return err == nil }

func TestArtifactAllow(t *testing.T) {
	fz, _ := sinkFor("fuzz", t.TempDir(), "")
	for p, want := range map[string]bool{
		"testdata/fuzz/F/abc":      true,
		"pkg/testdata/fuzz/F/abc":  true,
		"testdata/other/abc":       false,
		"xtestdata/fuzz/F/abc":     false,
		"testdata/fuzzy/abc":       false,
		"main.go":                  false,
		"pkg/testdata/fuzzer/abc":  false,
		"a/b/testdata/fuzz/F/abc2": true,
	} {
		if got := fz.allow(p); got != want {
			t.Errorf("fuzz allow(%q) = %v", p, got)
		}
	}
	b, _ := sinkFor("build", "", "o")
	b.dest = t.TempDir() // allow looks at what already exists there
	for p, want := range map[string]bool{"prog": true, "sub/prog": false, "testdata/fuzz/F/abc": false} {
		if got := b.allow(p); got != want {
			t.Errorf("build allow(%q) = %v", p, got)
		}
	}
}

func TestArtifactFuzzCorpus(t *testing.T) {
	root := t.TempDir()
	s, se := sinkFor("fuzz", root, "")
	s.write(tarOf(t, "testdata/fuzz/F/one", "pkg/testdata/fuzz/G/two"))
	s.end()
	if err := s.finish(0); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"testdata/fuzz/F/one", "pkg/testdata/fuzz/G/two"} {
		if !exists(filepath.Join(root, n)) {
			t.Errorf("%s not extracted", n)
		}
		if !strings.Contains(se.String(), "offload: new corpus file "+n+"\n") {
			t.Errorf("no line for %s: %q", n, se)
		}
	}
	// A path the rule does not allow fails the sink and prints no corpus line.
	root = t.TempDir()
	s, se = sinkFor("fuzz", root, "")
	s.write(tarOf(t, "evil.go"))
	s.end()
	if err := s.finish(0); err == nil || exists(filepath.Join(root, "evil.go")) || se.Len() != 0 {
		t.Errorf("%v %q", err, se)
	}
	// Nothing sent: nothing to report, and no error.
	s, se = sinkFor("fuzz", t.TempDir(), "")
	if err := s.finish(0); err != nil || se.Len() != 0 {
		t.Errorf("%v %q", err, se)
	}
}

func TestArtifactFuzzSkipsAnExistingCorpusFile(t *testing.T) {
	root := t.TempDir()
	old := filepath.Join(root, "testdata/fuzz/F/known")
	if err := os.MkdirAll(filepath.Dir(old), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(old, []byte("seed"), 0o644); err != nil {
		t.Fatal(err)
	}
	s, se := sinkFor("fuzz", root, "")
	if !s.allow("testdata/fuzz/F/known") {
		t.Error("allow refused a corpus path because the file exists")
	}
	s.write(tarOf(t, "testdata/fuzz/F/known", "testdata/fuzz/F/new"))
	s.end()
	if err := s.finish(0); err != nil {
		t.Fatalf("an already-known input aborted the extraction: %v", err)
	}
	if b, _ := os.ReadFile(old); string(b) != "seed" {
		t.Errorf("the existing seed was rewritten: %q", b)
	}
	if !exists(filepath.Join(root, "testdata/fuzz/F/new")) {
		t.Error("the new corpus file was not extracted")
	}
	if strings.Contains(se.String(), "F/known") || !strings.Contains(se.String(), "offload: new corpus file testdata/fuzz/F/new\n") {
		t.Errorf("report: %q", se)
	}
}

func TestArtifactBuildToDirectory(t *testing.T) {
	base := t.TempDir()
	existing := filepath.Join(base, "bin")
	_ = os.Mkdir(existing, 0o755)
	for _, out := range []string{existing, filepath.Join(base, "fresh", "dir") + "/"} {
		s, _ := sinkFor("build", "", out)
		s.write(tarOf(t, "prog", "other"))
		s.end()
		if err := s.finish(0); err != nil {
			t.Fatalf("%s: %v", out, err)
		}
		d := filepath.Clean(out)
		if !exists(filepath.Join(d, "prog")) || !exists(filepath.Join(d, "other")) {
			t.Errorf("%s: binaries missing", out)
		}
	}
	// A nested path is refused.
	s, _ := sinkFor("build", "", existing+"/")
	s.write(tarOf(t, "sub/prog"))
	s.end()
	if err := s.finish(0); err == nil || exists(filepath.Join(existing, "sub")) {
		t.Errorf("%v", err)
	}
	// The directory cannot be created.
	file := filepath.Join(base, "file")
	_ = os.WriteFile(file, nil, 0o644)
	s, _ = sinkFor("build", "", filepath.Join(file, "d")+"/")
	s.write(tarOf(t, "prog"))
	s.end()
	if err := s.finish(0); err == nil {
		t.Error("created a directory below a file")
	}
}

func leftovers(t *testing.T, dir string) []string {
	t.Helper()
	es, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range es {
		names = append(names, e.Name())
	}
	return names
}

func TestArtifactBuildToFile(t *testing.T) {
	base := t.TempDir()
	out := filepath.Join(base, "deep", "prog")
	s, _ := sinkFor("build", "", out)
	s.write(tarOf(t, "whatever"))
	s.end()
	if err := s.finish(0); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(out); err != nil || string(b) != "x" {
		t.Errorf("%q %v", b, err)
	}
	if got := leftovers(t, filepath.Dir(out)); len(got) != 1 || got[0] != "prog" {
		t.Errorf("temporary directory left: %v", got)
	}
	// An existing program is replaced.
	if err := os.Chmod(out, 0o755); err != nil {
		t.Fatal(err)
	}
	s, _ = sinkFor("build", "", out)
	s.write(tarOf(t, "again"))
	s.end()
	if err := s.finish(0); err != nil {
		t.Errorf("replacing: %v", err)
	}
	// No binary, then two binaries.
	if err := os.Chmod(out, 0o755); err != nil {
		t.Fatal(err)
	}
	s, _ = sinkFor("build", "", out)
	s.end()
	if err := s.finish(0); err == nil || !strings.Contains(err.Error(), "the build produced no binary") {
		t.Errorf("%v", err)
	}
	s, _ = sinkFor("build", "", out)
	s.write(tarOf(t, "a", "b"))
	s.end()
	if err := s.finish(0); err == nil || !strings.Contains(err.Error(), "the build produced 2 binaries") {
		t.Errorf("%v", err)
	}
	if got := leftovers(t, filepath.Dir(out)); len(got) != 1 {
		t.Errorf("temporary directory left: %v", got)
	}
}

func TestArtifactBuildFileRefusals(t *testing.T) {
	base := t.TempDir()
	// A symlink (not a regular file) at -o.
	link := filepath.Join(base, "link")
	if err := os.Symlink(base, link); err != nil {
		t.Fatal(err)
	}
	s, _ := sinkFor("build", "", link+"x")
	s.write(tarOf(t, "prog")) // link+"x" does not exist: fine
	s.end()
	if err := s.finish(0); err != nil {
		t.Errorf("a missing target: %v", err)
	}
	dangling := filepath.Join(base, "dangling")
	_ = os.Symlink(filepath.Join(base, "nowhere"), dangling)
	s, _ = sinkFor("build", "", dangling)
	s.write(tarOf(t, "prog"))
	s.end()
	if err := s.finish(0); err == nil || !strings.Contains(err.Error(), dangling+" exists and is not a regular file") {
		t.Errorf("%v", err)
	}
	// The parent is a file.
	file := filepath.Join(base, "file")
	_ = os.WriteFile(file, nil, 0o644)
	s, _ = sinkFor("build", "", filepath.Join(file, "prog"))
	s.write(tarOf(t, "prog"))
	s.end()
	if err := s.finish(0); err == nil {
		t.Error("the parent is a file")
	}
	// The parent cannot hold a temporary directory.
	if os.Geteuid() != 0 {
		ro := filepath.Join(base, "ro")
		_ = os.Mkdir(ro, 0o755)
		_ = os.Chmod(ro, 0o555)
		defer os.Chmod(ro, 0o755)
		s, _ = sinkFor("build", "", filepath.Join(ro, "prog"))
		s.write(tarOf(t, "prog"))
		s.end()
		if err := s.finish(0); err == nil {
			t.Error("a read-only parent")
		}
	}
}

func TestArtifactNotAskedFor(t *testing.T) {
	for _, c := range []struct{ op, out string }{{"test", ""}, {"exec", "x"}, {"build", ""}} {
		s, _ := sinkFor(c.op, t.TempDir(), c.out)
		s.write([]byte("junk"))
		s.write([]byte("more junk"))
		s.end()
		err := s.finish(0)
		if err == nil || err.Error() != "the agent sent results this request did not ask for" {
			t.Errorf("%+v: %v", c, err)
		}
	}
	// end with no chunk first starts the sink: the refusal still shows.
	s, _ := sinkFor("test", t.TempDir(), "")
	s.end()
	if err := s.finish(0); err == nil {
		t.Error("end alone was accepted")
	}
}

func TestArtifactFinish(t *testing.T) {
	// Nothing sent from a build into -o with a good exit: a refusal.
	s, _ := sinkFor("build", "", filepath.Join(t.TempDir(), "p"))
	if err := s.finish(0); err == nil || !strings.Contains(err.Error(), "the build produced no binary") {
		t.Errorf("%v", err)
	}
	// Each condition on its own keeps it quiet.
	for name, s := range map[string]*artifactSink{
		"failed exit": func() *artifactSink { s, _ := sinkFor("build", "", "p"); return s }(),
		"other op":    func() *artifactSink { s, _ := sinkFor("test", "", "p"); return s }(),
		"no -o":       func() *artifactSink { s, _ := sinkFor("build", "", ""); return s }(),
	} {
		code := 0
		if name == "failed exit" {
			code = 2
		}
		if err := s.finish(code); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	// A stream that never ended is cut short, and its files are not trusted.
	dir := t.TempDir()
	s, _ = sinkFor("build", "", dir+"/")
	s.write(tarOf(t, "prog"))
	if err := s.finish(0); err == nil || err.Error() != "the result stream was cut short" {
		t.Errorf("%v", err)
	}
	// A stream that failed keeps its own reason.
	s, _ = sinkFor("build", "", dir+"/")
	s.write(tarOf(t, "a/b"))
	if err := s.finish(0); err == nil || err.Error() == "the result stream was cut short" {
		t.Errorf("%v", err)
	}
	// An ended stream is not ended twice, and a second finish is as quiet.
	s, _ = sinkFor("build", "", t.TempDir()+"/")
	s.write(tarOf(t, "prog"))
	s.end()
	if err := s.finish(0); err != nil {
		t.Errorf("%v", err)
	}
}

func TestArtifactAbort(t *testing.T) {
	base := t.TempDir()
	out := filepath.Join(base, "prog")
	s, _ := sinkFor("build", "", out)
	s.abort() // never started: nothing to do
	s.write(tarOf(t, "prog")[:100])
	if s.tmp == "" || !exists(s.tmp) {
		t.Fatal("no temporary directory")
	}
	tmp := s.tmp
	s.abort()
	if exists(tmp) || exists(out) || s.tmp != "" {
		t.Errorf("abort left %v", leftovers(t, base))
	}
	// An ended sink aborts without waiting on anything.
	s, _ = sinkFor("build", "", out)
	s.write(tarOf(t, "prog"))
	s.end()
	tmp = s.tmp
	s.abort()
	if exists(tmp) {
		t.Error("an ended sink kept its temporary directory")
	}
	// A directory-mode sink has no temporary directory to remove.
	d := filepath.Join(base, "d") + "/"
	s, _ = sinkFor("build", "", d)
	s.write(tarOf(t, "prog"))
	s.end()
	s.abort()
	if !exists(filepath.Join(base, "d", "prog")) {
		t.Error("abort removed delivered results")
	}
}

// ---- ssh

func exitError(t *testing.T, code int) error {
	t.Helper()
	err := exec.Command("sh", "-c", "exit "+strconv.Itoa(code)).Run()
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		t.Fatalf("exit %d: %v", code, err)
	}
	return err
}

type zeroReader struct{ n int }

func (z *zeroReader) Read([]byte) (int, error) {
	if z.n++; z.n == 1 {
		return 0, nil
	}
	return 0, io.EOF
}

func TestSSHOutClassifies(t *testing.T) {
	mk := func(r io.Reader, werr error, msg string) *sshOut {
		b := &boundedBuf{}
		_, _ = b.Write([]byte(msg))
		return &sshOut{r: r, wait: func() error { return werr }, errs: b}
	}
	buf := make([]byte, 8)
	_, err := mk(strings.NewReader(""), exitError(t, 127), "  sh: not found \n").Read(buf)
	var te *TransportError
	if !errors.As(err, &te) || !errors.Is(err, ErrNotInstalled) || te.Msg != "the agent is not installed on the host: sh: not found" {
		t.Errorf("127: %v", err)
	}
	_, err = mk(strings.NewReader(""), exitError(t, 255), "  refused \n").Read(buf)
	wantErr(t, err, wire.CodeUnreachable, "host unreachable (ssh: refused)")
	if errors.As(err, &te) {
		t.Error("255 is a TransportError")
	}
	_, err = mk(strings.NewReader(""), exitError(t, 1), " bye \n").Read(buf)
	wantErr(t, err, wire.CodeUnreachable, "the agent exited before starting: bye")
	if errors.As(err, &te) {
		t.Error("1 is a TransportError")
	}
	_, err = mk(strings.NewReader(""), nil, "").Read(buf)
	wantErr(t, err, wire.CodeUnreachable, "the agent exited before starting: ")
	_, err = mk(strings.NewReader(""), errors.New("not an exit"), "").Read(buf)
	wantErr(t, err, wire.CodeUnreachable, "the agent exited before starting")

	// Once a byte arrived, the end of the stream is just the end.
	o := mk(strings.NewReader("x"), exitError(t, 255), "")
	o.wait = func() error { t.Error("wait called after output"); return nil }
	if n, err := o.Read(buf); n != 1 || err != nil {
		t.Errorf("%d %v", n, err)
	}
	if _, err := o.Read(buf); err != io.EOF {
		t.Errorf("%v", err)
	}
	// An empty read without an error classifies nothing.
	o = mk(&zeroReader{}, exitError(t, 255), "")
	o.wait = func() error { t.Error("wait called without an error"); return nil }
	if n, err := o.Read(buf); n != 0 || err != nil {
		t.Errorf("%d %v", n, err)
	}
}

func TestTrimMsgAndBoundedBuf(t *testing.T) {
	if got := trimMsg("  a b \n"); got != "a b" {
		t.Errorf("%q", got)
	}
	if got := trimMsg(strings.Repeat("a", 400)); len(got) != 400 {
		t.Errorf("400 bytes became %d", len(got))
	}
	if got := trimMsg(strings.Repeat("a", 401)); len(got) != 400 {
		t.Errorf("401 bytes became %d", len(got))
	}
	var b boundedBuf
	if n, _ := b.Write(bytes.Repeat([]byte("a"), 64<<10-1)); n != 64<<10-1 {
		t.Errorf("n=%d", n)
	}
	if n, _ := b.Write([]byte("bcd")); n != 3 {
		t.Errorf("n=%d", n)
	}
	if s := b.String(); len(s) != 64<<10 || !strings.HasSuffix(s, "ab") {
		t.Errorf("%d %q", len(s), s[len(s)-3:])
	}
	if n, _ := b.Write([]byte("zzz")); n != 3 || len(b.String()) != 64<<10 {
		t.Errorf("n=%d len=%d", n, len(b.String()))
	}
}

func TestSSHStartRefusals(t *testing.T) {
	_, _, _, err := (&SSH{Host: "a b", Agent: "v1"}).Start(context.Background())
	wantErr(t, err, wire.CodeUsage, `host "a b" is not a plain host name`)
	_, _, _, err = (&SSH{Host: "h", Agent: "../x"}).Start(context.Background())
	wantErr(t, err, wire.CodeUsage, `agent version "../x" is not a plain version`)
	_, _, _, err = (&SSH{Host: "h", Agent: "v1", Command: filepath.Join(t.TempDir(), "nossh")}).Start(context.Background())
	wantErr(t, err, wire.CodeUnreachable, "cannot run ssh")
}

func TestSSHStartPipeFailures(t *testing.T) {
	defer func(old func(context.Context, string, ...string) *exec.Cmd) { commandContext = old }(commandContext)
	boom := func(set func(*exec.Cmd)) {
		commandContext = func(ctx context.Context, name string, a ...string) *exec.Cmd {
			c := exec.CommandContext(ctx, name, a...)
			set(c)
			return c
		}
	}
	boom(func(c *exec.Cmd) { c.Stdin = strings.NewReader("") })
	_, _, _, err := (&SSH{Host: "h", Agent: "v1", Command: "true"}).Start(context.Background())
	if err == nil || !strings.Contains(err.Error(), "Stdin") {
		t.Errorf("stdin: %v", err)
	}
	boom(func(c *exec.Cmd) { c.Stdout = &bytes.Buffer{} })
	_, _, _, err = (&SSH{Host: "h", Agent: "v1", Command: "true"}).Start(context.Background())
	if err == nil || !strings.Contains(err.Error(), "Stdout") {
		t.Errorf("stdout: %v", err)
	}
}

func TestSSHStartRunsTheProgram(t *testing.T) {
	// An empty Command runs ssh from PATH, an explicit one runs that.
	dir := t.TempDir()
	mark := filepath.Join(t.TempDir(), "mark")
	_ = os.WriteFile(filepath.Join(dir, "ssh"), []byte("#!/bin/sh\necho path > "+mark+"\n"), 0o755)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	run := func(s *SSH) {
		in, out, wait, err := s.Start(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, out)
		_ = in.Close()
		_ = wait()
	}
	run(&SSH{Host: "h", Agent: "v1"})
	if b, _ := os.ReadFile(mark); string(b) != "path\n" {
		t.Errorf("ssh from PATH did not run: %q", b)
	}
	_ = os.Remove(mark)
	other := fakeSSH(t, "echo explicit > "+mark)
	run(&SSH{Host: "h", Agent: "v1", Command: other})
	if b, _ := os.ReadFile(mark); string(b) != "explicit\n" {
		t.Errorf("the Command did not run: %q", b)
	}
}

func TestSSHInstall(t *testing.T) {
	logs := t.TempDir()
	argv, stdin := filepath.Join(logs, "argv"), filepath.Join(logs, "stdin")
	ok := fakeSSH(t, "printf '%s\\n' \"$@\" > "+argv+"\ncat > "+stdin)
	s := &SSH{Host: "fractal", Agent: "v0.2.0", Command: ok}
	ctx := context.Background()

	wantErr(t, (&SSH{Host: "-x", Agent: "v1"}).Install(ctx, "1.27.4", ""), wire.CodeUsage, "host")
	wantErr(t, (&SSH{Host: "h", Agent: "a b"}).Install(ctx, "1.27.4", ""), wire.CodeUsage, "agent version")
	for _, v := range []string{"", "1", "1.27.4.5", "1.27.4; id", "123.1", "1.1234"} {
		wantErr(t, s.Install(ctx, v, ""), wire.CodeUsage, "go version")
	}

	// A tagged agent is built on the host from the published module.
	if err := s.Install(ctx, "1.27.4", ""); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(argv)
	for _, want := range []string{"BatchMode=yes", "--\nfractal\n", `sdk/go1.27.4/bin/go" install github.com/go-fleettools/offload/cmd/offload@v0.2.0`, `.cache/offload/bin/v0.2.0"`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("missing %q in\n%s", want, b)
		}
	}
	if strings.Contains(string(b), "offload.part") {
		t.Errorf("the tagged script uploads: %s", b)
	}
	if b, _ := os.ReadFile(stdin); len(b) != 0 {
		t.Errorf("stdin %q", b)
	}
	if err := s.Install(ctx, "1.27", ""); err != nil {
		t.Errorf("1.27: %v", err)
	}

	// A development binary is uploaded.
	bin := filepath.Join(t.TempDir(), "offload")
	_ = os.WriteFile(bin, []byte("BINARY"), 0o755)
	if err := s.Install(ctx, "1.27.4", bin); err != nil {
		t.Fatal(err)
	}
	b, _ = os.ReadFile(argv)
	if !strings.Contains(string(b), "cat > ") || !strings.Contains(string(b), "offload.part") || strings.Contains(string(b), "go install") {
		t.Errorf("%s", b)
	}
	if b, _ := os.ReadFile(stdin); string(b) != "BINARY" {
		t.Errorf("uploaded %q", b)
	}

	// Binary refusals.
	wantErr(t, s.Install(ctx, "1.27.4", filepath.Join(t.TempDir(), "missing")), wire.CodeSetup, "missing")
	wantErr(t, s.Install(ctx, "1.27.4", t.TempDir()), wire.CodeSetup, "agent binary is not a regular file under 512 MiB")
	big := filepath.Join(t.TempDir(), "big")
	f, _ := os.Create(big)
	_ = f.Truncate(512 << 20)
	_ = f.Close()
	skip := fakeSSH(t, "exit 0")
	if err := (&SSH{Host: "h", Agent: "v1", Command: skip}).Install(ctx, "1.27.4", big); err != nil {
		t.Errorf("512 MiB: %v", err)
	}
	_ = os.Truncate(big, 512<<20+1)
	wantErr(t, (&SSH{Host: "h", Agent: "v1", Command: skip}).Install(ctx, "1.27.4", big), wire.CodeSetup, "512 MiB")

	// The install failing.
	fail := fakeSSH(t, "echo 'no space left' >&2; exit 1")
	err := (&SSH{Host: "h", Agent: "v1", Command: fail}).Install(ctx, "1.27.4", "")
	wantErr(t, err, wire.CodeSetup, "installing the agent failed: exit status 1: no space left")

	// An empty Command is ssh from PATH.
	dir := t.TempDir()
	mark := filepath.Join(t.TempDir(), "mark")
	_ = os.WriteFile(filepath.Join(dir, "ssh"), []byte("#!/bin/sh\necho path > "+mark+"\n"), 0o755)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := (&SSH{Host: "h", Agent: "v1"}).Install(ctx, "1.27.4", ""); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(mark); string(b) != "path\n" {
		t.Errorf("%q", b)
	}
}

func TestDevAgentNameMissing(t *testing.T) {
	if n, err := DevAgentName(filepath.Join(t.TempDir(), "missing")); err == nil || n != "dev-" {
		t.Errorf("%q %v", n, err)
	}
}

// A file that is gone is the operating system's refusal, not the "changed"
// one: the two guards read the same bytes' worth of state differently.
func TestRunVanishedFileIsNotReportedAsChanged(t *testing.T) {
	_, err, _, _, _ := play(t, nil, simple, func(c *conv) {
		c.hello()
		_ = os.Remove(filepath.Join(c.dir, "a.go"))
		c.need(c.hashOf("a.go"))
	})
	wantErr(t, err, wire.CodeRefused, "a.go")
	if err != nil && strings.Contains(err.Error(), "changed while it was being sent") {
		t.Errorf("a missing file was called changed: %v", err)
	}
}

// A -o whose parent cannot be a directory makes the file-mode sink fail.
func TestBuildSinkParentIsAFile(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "f")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	a := newArtifactSink(&wire.Hello{Op: "build"}, dir, &Request{BuildOut: filepath.Join(blocker, "out")})
	if err := a.setup(); err == nil {
		t.Fatal("setup succeeded under a regular file")
	}
	if a.tmp != "" || a.fileOut != "" {
		t.Errorf("a failed setup left state: %q %q", a.tmp, a.fileOut)
	}
	// And the nearest input that works.
	b := newArtifactSink(&wire.Hello{Op: "build"}, dir, &Request{BuildOut: filepath.Join(dir, "new", "out")})
	if err := b.setup(); err != nil || b.tmp == "" {
		t.Fatalf("setup: %v tmp=%q", err, b.tmp)
	}
	b.abort()
}

func TestUploadScriptUsesAUniqueTempNameAndCleansUp(t *testing.T) {
	const dir = `"$HOME/.cache/offload/bin/v1"`
	a := uploadScript(dir)
	b := uploadScript(dir)
	if a == b {
		t.Fatal("two installs share one script, hence one temp name")
	}
	if strings.Contains(a, "offload.part ") || strings.Contains(a, `offload.part"`) {
		t.Errorf("shared temp name offload.part: %s", a)
	}
	if !strings.Contains(a, "trap 'rm -f ") || !strings.Contains(a, "EXIT") {
		t.Errorf("a failed upload leaves its temp file: %s", a)
	}
}
