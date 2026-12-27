// Not built on windows, like tree_test.go, whose helpers it uses.

//go:build !windows

package tree

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// materialise writes srcs into a fresh directory, the way the agent does on the
// host: inline bytes as they are, files on disk by copy. It returns the
// directory, which is NOT a checkout of anything — only what travelled.
func materialise(t *testing.T, srcs []Source) string {
	t.Helper()
	dest := t.TempDir()
	for _, s := range srcs {
		p := filepath.Join(dest, filepath.FromSlash(s.Entry.Path))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		body := s.Data
		if s.Abs != "" {
			b, err := os.ReadFile(s.Abs)
			if err != nil {
				t.Fatal(err)
			}
			body = b
		}
		if err := os.WriteFile(p, body, os.FileMode(s.Entry.Mode)); err != nil {
			t.Fatal(err)
		}
	}
	return dest
}

// gitOut runs git in dir and returns its combined output and exit status.
func gitOut(t *testing.T, dir string, args ...string) (string, int) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Stdin = nil
	out, err := cmd.CombinedOutput()
	code := 0
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return string(out), code
}

// TestCollectGitNamesTheTrackedFiles is the whole point of the flag: on the
// host, git must answer "which files does this checkout track?" exactly as it
// does here, and must not count an untracked file as tracked.
func TestCollectGitNamesTheTrackedFiles(t *testing.T) {
	root := t.TempDir()
	git(t, root, "init", "-q")
	write(t, root, "go.mod", "module x\n", 0o644)
	write(t, root, "a.go", "package x\n", 0o644)
	write(t, root, "pkg/b.go", "package pkg\n", 0o644)
	git(t, root, "add", ".")
	git(t, root, "commit", "-q", "-m", "init")
	write(t, root, "untracked.go", "package x\n", 0o644)
	write(t, root, ".a.go.swp", "editor\n", 0o644)

	srcs, _, err := Collect(root)
	if err != nil {
		t.Fatal(err)
	}
	gitSrcs, err := CollectGit(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidateManifest(manifestOf(append(srcs, gitSrcs...))); err != nil {
		t.Fatalf("the carried set must pass the agent's own validation: %v", err)
	}
	dest := materialise(t, append(srcs, gitSrcs...))

	out, code := gitOut(t, dest, "ls-files")
	if code != 0 {
		t.Fatalf("git ls-files on the host copy: exit %d\n%s", code, out)
	}
	want := "a.go\ngo.mod\npkg/b.go\n"
	if out != want {
		t.Errorf("tracked files = %q, want %q", out, want)
	}
	// The distinction a hygiene test depends on: the files that travelled but
	// are not in the index must not read as tracked.
	for _, no := range []string{"untracked.go", ".a.go.swp"} {
		if strings.Contains(out, no) {
			t.Errorf("%s is untracked here and must stay untracked there", no)
		}
	}
	if out, code := gitOut(t, dest, "status", "--porcelain"); code != 0 {
		t.Errorf("git status on the host copy: exit %d\n%s", code, out)
	} else if !strings.Contains(out, "?? untracked.go") {
		t.Errorf("git status does not see the untracked file:\n%s", out)
	}
}

// TestCollectGitCarriesNoHistory pins what the README promises: no object, no
// ref, no config travel, so the two consequences are exactly these two.
func TestCollectGitCarriesNoHistory(t *testing.T) {
	root := t.TempDir()
	git(t, root, "init", "-q")
	write(t, root, "go.mod", "module x\n", 0o644)
	git(t, root, "add", ".")
	git(t, root, "commit", "-q", "-m", "init")

	gitSrcs, err := CollectGit(root)
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, s := range gitSrcs {
		paths = append(paths, s.Entry.Path)
		if s.Abs != "" {
			t.Errorf("%s is read at send time; the index must be carried inline", s.Entry.Path)
		}
		if s.Entry.Mode != 0o644 {
			t.Errorf("%s has mode %o", s.Entry.Path, s.Entry.Mode)
		}
		if int64(len(s.Data)) != s.Entry.Size {
			t.Errorf("%s: %d bytes carried, manifest says %d", s.Entry.Path, len(s.Data), s.Entry.Size)
		}
	}
	for _, no := range []string{".git/config", ".git/logs/HEAD"} {
		for _, p := range paths {
			if p == no {
				t.Errorf("%s must never travel", no)
			}
		}
	}
	dest := materialise(t, gitSrcs)
	// No commit: HEAD cannot resolve, and the placeholders are not refs.
	if out, code := gitOut(t, dest, "rev-parse", "HEAD"); code == 0 {
		t.Errorf("git rev-parse HEAD answered %q; no history is carried, it must fail", out)
	}
	if out, code := gitOut(t, dest, "for-each-ref"); code != 0 || out != "" {
		t.Errorf("for-each-ref = %q (exit %d); the .gitkeep placeholders must not read as refs", out, code)
	}
	if out, code := gitOut(t, dest, "branch", "--list"); code != 0 || out != "" {
		t.Errorf("branch --list = %q (exit %d)", out, code)
	}
	// HEAD says where the directory came from rather than naming a real branch.
	head, err := os.ReadFile(filepath.Join(dest, ".git", "HEAD"))
	if err != nil {
		t.Fatal(err)
	}
	if string(head) != "ref: "+GitHeadRef+"\n" {
		t.Errorf("HEAD = %q", head)
	}
}

// TestCollectGitInAWorktree: there .git is a regular FILE and the index lives
// under the main repository, so a path joined from root reads nothing.
func TestCollectGitInAWorktree(t *testing.T) {
	main := t.TempDir()
	git(t, main, "init", "-q", "-b", "main")
	write(t, main, "go.mod", "module x\n", 0o644)
	write(t, main, "only-on-main.go", "package x\n", 0o644)
	git(t, main, "add", ".")
	git(t, main, "commit", "-q", "-m", "init")
	wt := filepath.Join(t.TempDir(), "wt")
	git(t, main, "worktree", "add", "-q", "-b", "side", wt)
	if fi, err := os.Lstat(filepath.Join(wt, ".git")); err != nil {
		t.Fatal(err)
	} else if fi.IsDir() {
		t.Skip("this git makes .git a directory in a worktree; the case under test does not arise")
	}
	write(t, wt, "only-on-side.go", "package x\n", 0o644)
	git(t, wt, "add", "only-on-side.go")

	gitSrcs, err := CollectGit(wt)
	if err != nil {
		t.Fatal(err)
	}
	srcs, _, err := Collect(wt)
	if err != nil {
		t.Fatal(err)
	}
	dest := materialise(t, append(srcs, gitSrcs...))
	out, code := gitOut(t, dest, "ls-files")
	if code != 0 {
		t.Fatalf("git ls-files: exit %d\n%s", code, out)
	}
	if !strings.Contains(out, "only-on-side.go") {
		t.Errorf("the worktree's own index did not travel:\n%s", out)
	}
}

// TestCollectGitWithoutAnIndex: nothing has ever been staged, so there is no
// index file. Git reads that as an empty index; carrying none says the same.
func TestCollectGitWithoutAnIndex(t *testing.T) {
	root := t.TempDir()
	git(t, root, "init", "-q")
	if _, err := os.Stat(filepath.Join(root, ".git", "index")); err == nil {
		t.Skip("this git writes an index at init; the case under test does not arise")
	}
	gitSrcs, err := CollectGit(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range gitSrcs {
		if s.Entry.Path == ".git/index" {
			t.Fatal("an index was carried where the repository has none")
		}
	}
	write(t, root, "go.mod", "module x\n", 0o644)
	dest := materialise(t, gitSrcs)
	if out, code := gitOut(t, dest, "ls-files"); code != 0 || out != "" {
		t.Errorf("ls-files = %q (exit %d), want nothing tracked", out, code)
	}
}

// TestCollectGitOutsideARepository must say so rather than carry a .git that
// describes nothing.
func TestCollectGitOutsideARepository(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "sub")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// GIT_CEILING_DIRECTORIES stops the walk up, in case the test machine's
	// temporary directory sits inside a checkout.
	t.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(dir))
	_, err := CollectGit(dir)
	if err == nil {
		t.Fatal("want a refusal outside a repository")
	}
	// It must be git's own failure, carrying its status and what it said. The
	// next guard down also refuses an empty answer, so a refusal alone would be
	// satisfied by a reading that never looked at the exit status.
	if !strings.Contains(err.Error(), "exit status") {
		t.Errorf("the refusal must carry git's exit status: %v", err)
	}
	if strings.Contains(err.Error(), "empty answer") {
		t.Errorf("git failed; it did not answer nothing: %v", err)
	}
	if !strings.Contains(err.Error(), dir) {
		t.Errorf("the refusal must name the directory asked about: %v", err)
	}
}

// TestCollectGitRefusesAnOversizeIndex: the index is one blob frame like any
// other file, and the refusal must name it.
func TestCollectGitRefusesAnOversizeIndex(t *testing.T) {
	root := t.TempDir()
	git(t, root, "init", "-q")
	write(t, root, "go.mod", "module x\n", 0o644)
	git(t, root, "add", ".")
	defer func(n int64) { collectFile = n }(collectFile)
	collectFile = 8
	_, err := CollectGit(root)
	if !errors.Is(err, ErrLimit) {
		t.Fatalf("err = %v, want ErrLimit", err)
	}
	if !strings.Contains(err.Error(), "index") {
		t.Errorf("the refusal must name the index: %v", err)
	}
}

// errBrokenRead stands for a device that goes away between the open and the
// read. No path on a working machine produces it, so the openIndex seam is the
// only way to assert what happens then.
var errBrokenRead = errors.New("the device was lost mid-read")

// deadReader is what openIndex hands back when it fails: readable, so a caller
// that ignored the failure reads from it and answers wrongly instead of
// crashing on a nil reader. os.Open behaves the same way.
type deadReader struct{}

func (deadReader) Read([]byte) (int, error) { return 0, errBrokenRead }
func (deadReader) Close() error             { return nil }

// swapOpenIndex replaces the seam for one test and puts it back.
func swapOpenIndex(t *testing.T, f func(string) (io.ReadCloser, error)) {
	t.Helper()
	old := openIndex
	t.Cleanup(func() { openIndex = old })
	openIndex = f
}

// TestReadIndexWithoutAFile pins both sides of the Lstat guard: the error comes
// back as git's own kind of absence, which CollectGit reads as "nothing has
// been staged yet", and it is NOT the refusal of a wrong file kind.
// TestAbsentFileIsNotARegularFile pins the property both checks in readIndex
// lean on when Lstat describes nothing: the stand-in must read as an irregular
// file, so a lost error return is answered wrongly rather than plausibly. A
// zero fs.FileMode does not have that property — IsRegular() is true for it —
// which is why the mode is named instead of left at the zero value.
func TestAbsentFileIsNotARegularFile(t *testing.T) {
	var fi fs.FileInfo = absentFile{}
	if fi.Mode().IsRegular() {
		t.Errorf("absentFile mode %s reads as a regular file", fi.Mode())
	}
	if !fs.FileMode(0).IsRegular() {
		t.Error("a zero mode no longer reads as a regular file: the reason given in git.go is stale")
	}
}

func TestReadIndexWithoutAFile(t *testing.T) {
	data, err := readIndex(filepath.Join(t.TempDir(), gitIndexName))
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("err = %v, want fs.ErrNotExist", err)
	}
	if errors.Is(err, ErrPath) {
		t.Errorf("a missing index is not a wrong file kind: %v", err)
	}
	if data != nil {
		t.Errorf("%d bytes came back with the error", len(data))
	}
	// The nearest input that does not trip it: that same path, as a file.
	dir := t.TempDir()
	write(t, dir, gitIndexName, "DIRC\x00", 0o644)
	if data, err := readIndex(filepath.Join(dir, gitIndexName)); err != nil {
		t.Fatalf("a regular index must be read: %v", err)
	} else if string(data) != "DIRC\x00" {
		t.Errorf("data = %q", data)
	}
}

// TestCollectGitRefusesAnIndexThatIsNotAFile: the kind is judged before the
// open, which is what keeps a FIFO from holding the run for ever. A directory
// is the case that can be asserted without a reader that never comes.
func TestCollectGitRefusesAnIndexThatIsNotAFile(t *testing.T) {
	root := t.TempDir()
	git(t, root, "init", "-q")
	idx := filepath.Join(root, ".git", gitIndexName)
	if err := os.RemoveAll(idx); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(idx, 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := CollectGit(root)
	if !errors.Is(err, ErrPath) {
		t.Fatalf("err = %v, want ErrPath", err)
	}
	if !strings.Contains(err.Error(), "not a regular file") {
		t.Errorf("the refusal must say what is wrong with it: %v", err)
	}
}

// TestReadIndexWhenTheOpenFails: Lstat accepted the file and the open failed all
// the same — a mode changed under us, a mount revoked. The error must be the
// open's own, not something read from the reader handed back with it.
func TestReadIndexWhenTheOpenFails(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, gitIndexName, "DIRC\x00", 0o644)
	swapOpenIndex(t, func(string) (io.ReadCloser, error) { return deadReader{}, fs.ErrPermission })

	_, err := readIndex(filepath.Join(dir, gitIndexName))
	if !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("err = %v, want fs.ErrPermission", err)
	}
	if errors.Is(err, errBrokenRead) {
		t.Errorf("the reader handed back with the failure was read from: %v", err)
	}
	if !strings.Contains(err.Error(), gitIndexName) {
		t.Errorf("the refusal must name the index: %v", err)
	}
}

// TestReadIndexWhenTheReadFails: the open succeeded and the bytes did not come.
// Nothing may be answered then — an empty index reads as "this checkout tracks
// no file at all", which is exactly the lie a hygiene test would believe.
func TestReadIndexWhenTheReadFails(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, gitIndexName, "DIRC\x00", 0o644)
	swapOpenIndex(t, func(string) (io.ReadCloser, error) { return deadReader{}, nil })

	data, err := readIndex(filepath.Join(dir, gitIndexName))
	if !errors.Is(err, errBrokenRead) {
		t.Fatalf("err = %v, want errBrokenRead", err)
	}
	if data != nil {
		t.Errorf("%d bytes came back with the error", len(data))
	}
	if !strings.Contains(err.Error(), "reading the git index") {
		t.Errorf("the refusal must say the read is what failed: %v", err)
	}
}

// TestCollectGitWhenGitAnswersNothing: the git directory is asked of git, so a
// program that exits 0 without printing — another "git" earlier on PATH — must
// be refused. Joining an empty answer would read "index" relative to the working
// directory: some other repository's staging area, or nothing at all.
func TestCollectGitWhenGitAnswersNothing(t *testing.T) {
	const silent = "/usr/bin/true"
	if _, err := os.Stat(silent); err != nil {
		t.Skipf("no program here that exits 0 without printing: %v", err)
	}
	root := t.TempDir()
	git(t, root, "init", "-q")
	bin := t.TempDir()
	if err := os.Symlink(silent, filepath.Join(bin, "git")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)

	srcs, err := CollectGit(root)
	if err == nil {
		t.Fatalf("want a refusal when git answers nothing; got %d sources", len(srcs))
	}
	if !strings.Contains(err.Error(), "empty answer") {
		t.Errorf("err = %v, want the empty answer named", err)
	}
	if !strings.Contains(err.Error(), root) {
		t.Errorf("the refusal must name the directory asked about: %v", err)
	}
}
