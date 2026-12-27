package cli

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/go-fleettools/offload/internal/wire"
)

func TestWithGitFlagParses(t *testing.T) {
	defer crashAsFailure(t)
	o, rest, err := ParseOptions([]string{"--with-git", "-count=1", "./..."}, noenv)
	if err != nil {
		t.Fatal(err)
	}
	if !o.WithGit || !o.Set["with-git"] {
		t.Errorf("--with-git not recorded: %+v", o)
	}
	if strings.Join(rest, " ") != "-count=1 ./..." {
		t.Errorf("rest = %q", rest)
	}
	// Absent, it must stay off: the .git of a checkout travels only on request.
	o, _, err = ParseOptions([]string{"./..."}, noenv)
	if err != nil || o.WithGit || o.Set["with-git"] {
		t.Errorf("default: %+v %v", o, err)
	}
}

// TestWithGitShipsTheGitDirectory reads the manifest the client announced, which
// is what the host will materialise: the flag is useless unless those four paths
// are in it, and a run without the flag must announce none of them.
func TestWithGitShipsTheGitDirectory(t *testing.T) {
	d := gitModule(t)
	// Stage the tree, so there is an index to carry at all.
	if err := exec.Command("git", "-C", d, "add", "-A").Run(); err != nil {
		t.Fatal(err)
	}

	tr := &scripted{}
	if _, _, err := runCLI(t, d, tr, "test", "--with-git", "./..."); err != nil {
		t.Fatal(err)
	}
	in := map[string]bool{}
	for _, e := range tr.hello.Manifest {
		in[e.Path] = true
	}
	for _, p := range []string{".git/HEAD", ".git/index", ".git/objects/info/.gitkeep", ".git/refs/.gitkeep"} {
		if !in[p] {
			t.Errorf("%s was not announced; manifest %v", p, in)
		}
	}
	// The tree itself must still travel, and nothing may carry a ref or a config.
	if !in["go.mod"] || !in["a.go"] {
		t.Errorf("the tree stopped travelling: %v", in)
	}
	for p := range in {
		if p == ".git/config" || strings.HasPrefix(p, ".git/logs/") {
			t.Errorf("%s has no business travelling", p)
		}
	}

	tr = &scripted{}
	if _, _, err := runCLI(t, d, tr, "test", "./..."); err != nil {
		t.Fatal(err)
	}
	for _, e := range tr.hello.Manifest {
		if strings.HasPrefix(e.Path, ".git/") {
			t.Errorf("%s travelled without --with-git", e.Path)
		}
	}
}

// TestWithGitRefusedWhereItDoesNothing pins the two refusals: without them the
// flag would be dropped in silence, and a test written against it would read a
// missing .git as "this host does not carry one".
func TestWithGitRefusedWhereItDoesNothing(t *testing.T) {
	d := gitModule(t)
	for _, a := range [][]string{
		{"test", "--with-git", "--delegate", "/nowhere/delegate", "./..."},
		{"status", "--with-git"},
	} {
		tr := &scripted{}
		_, se, err := runCLI(t, d, tr, a...)
		if exitCode(err) != wire.CodeUsage {
			t.Errorf("%q: %v", a, err)
		}
		if tr.started != 0 {
			t.Errorf("%q: a usage error reached the transport", a)
		}
		if !strings.Contains(se+errText(err), "--with-git") {
			t.Errorf("%q: the message does not name the flag: %q %v", a, se, err)
		}
	}
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
