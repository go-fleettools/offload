// Not built on windows: these tests drive the agent with the scripted
// transport of guards_test.go, which is POSIX-only there.

//go:build !windows

package client

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"io"
	"os/exec"
	"strings"
	"testing"

	"github.com/go-fleettools/offload/internal/tree"
	"github.com/go-fleettools/offload/internal/wire"
)

// gitPaths are the manifest paths that came from CollectGit.
func gitPaths(m []wire.Entry) []string {
	var ps []string
	for _, e := range m {
		if strings.HasPrefix(e.Path, ".git/") {
			ps = append(ps, e.Path)
		}
	}
	return ps
}

// TestRunWithGitRefusesWhenGitCannotAnswer: --with-git promises the host a .git
// the test can question, so a CollectGit that cannot build one stops the run
// here, with its own message. Going on would ship a tree with no .git at all and
// the failure would land on the host, far from its cause. tree.Collect already
// needs git, so this failure is reached through the same seam as absPath's. The
// nearest input that does not trip it is the same tree without the flag, which
// carries no .git and runs.
func TestRunWithGitRefusesWhenGitCannotAnswer(t *testing.T) {
	never := scripted(func(in *io.PipeReader, out *io.PipeWriter) { t.Error("the transport was started") })
	r, _, _ := req("test", module(t, simple), "1.27.4", ".")
	r.WithGit = true
	boom := errors.New("the git index /x/.git/index is over 67108864 bytes")
	old := collectGit
	collectGit = func(string) ([]tree.Source, error) { return nil, boom }
	res, err := Run(context.Background(), never, r)
	collectGit = old
	if res != nil {
		t.Errorf("a result came with the failure: %+v", res)
	}
	wantErr(t, err, wire.CodeRefused, "is over 67108864 bytes")

	var manifest []wire.Entry
	r.WithGit = false
	res, err = Run(context.Background(), scripted(func(in *io.PipeReader, out *io.PipeWriter) {
		c := &conv{in: in, out: out}
		c.hello()
		manifest = c.h.Manifest
		c.need()
		for {
			if ty, _, err := wire.ReadFrame(c.in, wire.MaxFrame); err != nil || ty == wire.TEnd {
				break
			}
		}
		c.send(wire.TExit, wire.Exit{})
	}), r)
	if err != nil || res == nil || res.Code != 0 {
		t.Fatalf("without the flag the same tree must run: %v %+v", err, res)
	}
	if ps := gitPaths(manifest); len(ps) != 0 {
		t.Errorf("a .git travelled without the flag: %v", ps)
	}
}

// TestRunWithGitUploadsTheCarriedBytes: a carried .git file has no path on disk
// — its bytes were read and hashed when the manifest was built, because git
// rewrites its index whenever it refreshes a stat. blob.read must hand those
// very bytes back; reading a path instead (there is none) turns every upload of
// a carried file into a refusal.
func TestRunWithGitUploadsTheCarriedBytes(t *testing.T) {
	dir := module(t, simple)
	// git init leaves no index file; staging writes the real one this ships.
	if out, err := exec.Command("git", "-C", dir, "add", "-A").CombinedOutput(); err != nil {
		t.Fatalf("git add: %v: %s", err, out)
	}
	r, _, _ := req("test", dir, "1.27.4", ".")
	r.WithGit = true

	got := map[string][]byte{}
	var manifest []wire.Entry
	res, err := Run(context.Background(), scripted(func(in *io.PipeReader, out *io.PipeWriter) {
		c := &conv{in: in, out: out, dir: dir}
		c.hello()
		manifest = c.h.Manifest
		// Distinct hashes only: the two empty placeholders share one, and the
		// client refuses the same blob asked for twice.
		seen := map[string]bool{}
		var hs []string
		for _, e := range c.h.Manifest {
			if strings.HasPrefix(e.Path, ".git/") && !seen[e.Hash] {
				seen[e.Hash] = true
				hs = append(hs, e.Hash)
			}
		}
		c.need(hs...)
		for {
			ty, p, err := wire.ReadFrame(c.in, wire.MaxFrame)
			if err != nil || ty == wire.TEnd {
				break
			}
			if ty == wire.TBlob && len(p) >= 32 {
				got[hex.EncodeToString(p[:32])] = append([]byte(nil), p[32:]...)
			}
		}
		c.send(wire.TExit, wire.Exit{})
	}), r)
	if err != nil || res == nil || res.Code != 0 {
		t.Fatalf("%v %+v", err, res)
	}

	byPath := map[string]wire.Entry{}
	for _, e := range manifest {
		byPath[e.Path] = e
	}
	for _, p := range []string{".git/HEAD", ".git/objects/info/.gitkeep", ".git/refs/.gitkeep", ".git/index"} {
		if _, ok := byPath[p]; !ok {
			t.Fatalf("%s is not in the manifest: %v", p, gitPaths(manifest))
		}
	}
	body, ok := got[byPath[".git/HEAD"].Hash]
	if !ok {
		t.Fatalf(".git/HEAD never arrived")
	}
	if string(body) != "ref: "+tree.GitHeadRef+"\n" {
		t.Errorf(".git/HEAD arrived as %q", body)
	}
	// The placeholders carry nothing, and nothing is what must arrive.
	if body, ok := got[byPath[".git/objects/info/.gitkeep"].Hash]; !ok || len(body) != 0 {
		t.Errorf("the placeholder arrived as %q (present: %v)", body, ok)
	}
	idx, ok := got[byPath[".git/index"].Hash]
	if !ok {
		t.Fatalf(".git/index never arrived")
	}
	// DIRC is git's index signature: what arrived is the real staging area,
	// not an empty file the client made up.
	if !bytes.HasPrefix(idx, []byte("DIRC")) {
		t.Errorf(".git/index arrived as %d bytes starting %q", len(idx), idx[:min(4, len(idx))])
	}
	if int64(len(idx)) != byPath[".git/index"].Size {
		t.Errorf(".git/index arrived as %d bytes, the manifest announced %d", len(idx), byPath[".git/index"].Size)
	}
}
