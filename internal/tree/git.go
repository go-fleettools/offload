package tree

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-fleettools/offload/internal/wire"
)

// GitHeadRef is the branch the carried .git/HEAD points at. It is unborn on
// purpose: no commit is carried, so any name would be a lie, and this one says
// in the checkout itself where the directory came from. It is not a branch of
// the real repository, so a run that writes to it cannot be mistaken for work.
const GitHeadRef = "refs/heads/offload-no-history"

// gitIndexName is the file git keeps the staging area in, relative to the git
// directory. It is the only real byte stream CollectGit carries.
const gitIndexName = "index"

// CollectGit returns the smallest set of files that lets git answer "which
// files does this checkout track?" on the host: the real .git/index, a
// synthesised unborn .git/HEAD, and an empty placeholder in objects/ and refs/
// so those directories exist (git refuses a .git without them). The bytes are
// carried inline, so nothing is read again at send time: git rewrites its index
// whenever it refreshes a stat, and a second read would be a different file.
//
// What it deliberately does NOT carry:
//   - .git/config, which can hold remote URLs, insteadOf rules and credential
//     helpers. The measurement says git does not need it here.
//   - any object or ref, so there is no history on the host. The consequences
//     are documented in the README: git rev-parse HEAD fails, and git status
//     reads every tracked file as added.
func CollectGit(root string) ([]Source, error) {
	dir, err := gitDir(root)
	if err != nil {
		return nil, err
	}
	srcs := []Source{
		gitSource(".git/HEAD", []byte("ref: "+GitHeadRef+"\n")),
		gitSource(".git/objects/info/.gitkeep", nil),
		gitSource(".git/refs/.gitkeep", nil),
	}
	data, err := readIndex(filepath.Join(dir, gitIndexName))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		// A repository where nothing has ever been staged has no index file,
		// and git reads that as an empty one. Carrying nothing says the same.
		return srcs, nil
	case err != nil:
		return nil, err
	}
	return append(srcs, gitSource(".git/"+gitIndexName, data)), nil
}

// absentFile stands for the file Lstat could not describe: it leaves no
// FileInfo at all. readIndex substitutes it so the checks below judge a value
// instead of dereferencing nothing: a change that lost the error return must
// then answer wrongly, where a test can see it, rather than crash on a nil
// FileInfo, which would say nothing about what either check is for.
//
// Its mode is fs.ModeIrregular, "nothing is known about this file", which is
// the refusing answer. A zero mode would NOT do, measured here on 2026-12-27:
// fs.FileMode(0).IsRegular() is TRUE — zero means a regular file with no
// permission bits — so a zero-mode stand-in walks straight through the kind
// check, the open then fails with the same fs.ErrNotExist the missing index
// would carry, and a dropped error return answers plausibly instead of wrongly.
type absentFile struct{}

func (absentFile) Name() string       { return "" }
func (absentFile) Size() int64        { return 0 }
func (absentFile) Mode() fs.FileMode  { return fs.ModeIrregular }
func (absentFile) ModTime() time.Time { return time.Time{} }
func (absentFile) IsDir() bool        { return false }
func (absentFile) Sys() any           { return nil }

// openIndex opens the index for reading. Tests replace it to reach the two
// failures a real checkout meets only through a broken repository or a device
// that goes away: an open that fails on a file Lstat has just accepted, and a
// read that fails after a successful open. Like os.Open, which hands back a nil
// *os.File inside a non-nil interface, it hands back a reader even when it
// fails, so a caller that lost the error check answers wrongly instead of
// crashing — a wrong answer is what a test can assert.
var openIndex = func(path string) (io.ReadCloser, error) { return os.Open(path) }

// readIndex reads the whole index, refusing anything that is not a regular file
// and anything over the per-file limit. The kind is judged BEFORE the open, by
// Lstat: opening a FIFO read-only blocks until someone writes to it, so a check
// made on the open file would never be reached. The limit is enforced on the
// READ, not on the size stat, so a file that grows between the two cannot be
// pulled into memory whole.
func readIndex(path string) ([]byte, error) {
	fi, err := os.Lstat(path)
	if fi == nil {
		fi = absentFile{}
	}
	if err != nil {
		return nil, err // fs.ErrNotExist is the caller's "no index yet"
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: the git index %s is not a regular file (%s)", ErrPath, path, fi.Mode())
	}
	f, err := openIndex(path)
	if err != nil {
		return nil, fmt.Errorf("the git index %s: %w", path, err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, collectFile+1))
	if err != nil {
		return nil, fmt.Errorf("reading the git index %s: %w", path, err)
	}
	if int64(len(data)) > collectFile {
		return nil, fmt.Errorf("%w: the git index %s is over %d bytes", ErrLimit, path, collectFile)
	}
	return data, nil
}

// gitSource is one carried file, hashed over the bytes being carried.
func gitSource(path string, data []byte) Source {
	sum := sha256.Sum256(data)
	return Source{
		Entry: wire.Entry{Path: path, Mode: 0o644, Size: int64(len(data)), Hash: hex.EncodeToString(sum[:])},
		Data:  data,
	}
}

// gitDir is root's git directory, asked of git rather than assumed: in a
// worktree .git is a regular file and the index lives under
// <main>/.git/worktrees/<name>/, so joining root with ".git/index" reads the
// wrong repository's index, or nothing at all.
func gitDir(root string) (string, error) {
	cmd := exec.Command("git", "-C", root, "rev-parse", "--absolute-git-dir")
	var out, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &stderr
	cmd.Stdin = nil
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git rev-parse --absolute-git-dir in %s: %w: %s", root, err, strings.TrimSpace(stderr.String()))
	}
	dir := strings.TrimRight(out.String(), "\n")
	if dir == "" {
		return "", fmt.Errorf("git rev-parse --absolute-git-dir in %s: empty answer", root)
	}
	return dir, nil
}
