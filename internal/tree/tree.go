// Package tree builds, validates and extracts the file trees that cross
// between the machines. Every path that comes from the other side or from git
// goes through CleanRel; nothing else decides what may be written where.
package tree

import (
	"archive/tar"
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

	"github.com/go-fleettools/offload/internal/wire"
)

// Bounds on what one request may carry.
const (
	MaxEntries = 200000
	MaxFile    = wire.MaxFrame - 64 // one blob frame holds hash + file
	MaxTotal   = 2 << 30
	MaxPath    = 4096
	MaxName    = 255
)

// The limits Collect enforces; variables only so a test can lower them.
var (
	collectEntries = MaxEntries
	collectFile    = int64(MaxFile)
	collectTotal   = int64(MaxTotal)
)

// ErrPath is wrapped by every path refusal.
var ErrPath = errors.New("refused path")

// ErrLimit is wrapped by every size or count refusal.
var ErrLimit = errors.New("refused: over a size limit")

// CleanRel returns p when it is a clean, relative, slash-separated path with no
// "." or ".." component, no empty component, no backslash, no NUL and no
// control character; otherwise it returns an error wrapping ErrPath.
func CleanRel(p string) (string, error) {
	if p == "" {
		return "", fmt.Errorf("%w: empty path", ErrPath)
	}
	if len(p) > MaxPath {
		return "", fmt.Errorf("%w: longer than %d bytes", ErrPath, MaxPath)
	}
	if strings.HasPrefix(p, "/") {
		return "", fmt.Errorf("%w: %q is absolute", ErrPath, p)
	}
	for i := 0; i < len(p); i++ {
		if c := p[i]; c < 0x20 || c == 0x7f || c == '\\' {
			return "", fmt.Errorf("%w: %q holds a control character or backslash", ErrPath, p)
		}
	}
	for _, c := range strings.Split(p, "/") {
		switch {
		case c == "" || c == "." || c == "..":
			return "", fmt.Errorf("%w: %q has component %q", ErrPath, p, c)
		case len(c) > MaxName:
			return "", fmt.Errorf("%w: a component of %q is longer than %d bytes", ErrPath, p, MaxName)
		}
	}
	return p, nil
}

// ValidateManifest checks a manifest received from the network.
func ValidateManifest(m []wire.Entry) error {
	if len(m) > MaxEntries {
		return fmt.Errorf("%w: %d files (limit %d)", ErrLimit, len(m), MaxEntries)
	}
	seen := make(map[string]struct{}, len(m))
	var total int64
	for _, e := range m {
		if _, err := CleanRel(e.Path); err != nil {
			return err
		}
		top, _, _ := strings.Cut(e.Path, "/")
		if strings.HasPrefix(top, ".offload-") && !(top == ".offload-bin" && strings.Contains(e.Path, "/")) {
			return fmt.Errorf("%w: %q is in a reserved directory", ErrPath, e.Path)
		}
		if _, dup := seen[e.Path]; dup {
			return fmt.Errorf("%w: %q listed twice", ErrPath, e.Path)
		}
		seen[e.Path] = struct{}{}
		if e.Mode != 0o644 && e.Mode != 0o755 {
			return fmt.Errorf("refused: %q has mode %o (only 644 and 755)", e.Path, e.Mode)
		}
		if e.Size < 0 || e.Size > MaxFile {
			return fmt.Errorf("%w: %q is %d bytes (limit %d)", ErrLimit, e.Path, e.Size, MaxFile)
		}
		if _, err := ParseHash(e.Hash); err != nil {
			return fmt.Errorf("refused: %q: %w", e.Path, err)
		}
		total += e.Size
		if total > MaxTotal {
			return fmt.Errorf("%w: the tree exceeds %d bytes", ErrLimit, int64(MaxTotal))
		}
	}
	// A file may not also be a directory of another entry.
	for p := range seen {
		for i := 0; i < len(p); i++ {
			if p[i] == '/' {
				if _, clash := seen[p[:i]]; clash {
					return fmt.Errorf("%w: %q is both a file and a directory", ErrPath, p[:i])
				}
			}
		}
	}
	return nil
}

// ParseHash decodes a hex sha256.
func ParseHash(h string) ([32]byte, error) {
	var out [32]byte
	if len(h) != 64 {
		return out, errors.New("hash is not 64 hex digits")
	}
	b, err := hex.DecodeString(h)
	if err != nil {
		return out, errors.New("hash is not hex")
	}
	copy(out[:], b)
	if strings.ToLower(h) != h {
		return out, errors.New("hash is not lower-case hex")
	}
	return out, nil
}

// Source is a file to send: its manifest entry and where to read it. Abs is
// the file on disk; when it is empty the bytes are Data, already read and
// already hashed, for a file whose content is built here or must not be read
// twice (see CollectGit).
type Source struct {
	Entry wire.Entry
	Abs   string
	Data  []byte
}

// Collect lists the tracked and untracked-but-not-ignored regular files under
// root (git's own view, so .gitignore is respected and testdata is included),
// skipping deleted files, symlinks and submodules. It returns warnings for what
// it skipped.
func Collect(root string) ([]Source, []string, error) {
	cmd := exec.Command("git", "-C", root, "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	var out, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &stderr
	cmd.Stdin = nil
	if err := cmd.Run(); err != nil {
		return nil, nil, fmt.Errorf("git ls-files in %s: %w: %s", root, err, strings.TrimSpace(stderr.String()))
	}
	var srcs []Source
	var warns []string
	seen := map[string]bool{}
	var total int64
	for _, p := range strings.Split(out.String(), "\x00") {
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		if _, err := CleanRel(p); err != nil {
			return nil, nil, err
		}
		abs := filepath.Join(root, filepath.FromSlash(p))
		fi, err := os.Lstat(abs)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			continue // deleted in the working tree
		case err != nil:
			return nil, nil, err
		case fi.Mode()&fs.ModeSymlink != 0:
			warns = append(warns, fmt.Sprintf("skipped symlink %s", p))
			continue
		case !fi.Mode().IsRegular():
			continue // a submodule's directory
		}
		if len(srcs) >= collectEntries {
			return nil, nil, fmt.Errorf("%w: more than %d files", ErrLimit, collectEntries)
		}
		if fi.Size() > collectFile {
			return nil, nil, fmt.Errorf("%w: %s is %d bytes (limit %d); ignore it or move it out of the module", ErrLimit, p, fi.Size(), collectFile)
		}
		total += fi.Size()
		if total > collectTotal {
			return nil, nil, fmt.Errorf("%w: the tree exceeds %d bytes", ErrLimit, collectTotal)
		}
		h, size, err := HashFile(abs)
		if err != nil {
			return nil, nil, err
		}
		mode := uint32(0o644)
		if fi.Mode()&0o111 != 0 {
			mode = 0o755
		}
		srcs = append(srcs, Source{Entry: wire.Entry{Path: p, Mode: mode, Size: size, Hash: h}, Abs: abs})
	}
	return srcs, warns, nil
}

// HashFile returns the hex sha256 and size of a file.
func HashFile(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// beforeOpen runs between SafeCreate's last check and its open; a test swaps the
// path there (the window a same-uid process has).
var beforeOpen = func(string) {}

// truncate empties the file SafeCreate just judged; a variable only so a test
// can make it fail (a truncate of a writable regular file does not fail on its own).
var truncate = func(f *os.File) error { return f.Truncate(0) }

// SafeCreate creates (truncating) the regular file rel under dest, creating
// parent directories, and refuses to pass through or replace a symlink.
func SafeCreate(dest, rel string, mode fs.FileMode) (*os.File, error) {
	if _, err := CleanRel(rel); err != nil {
		return nil, err
	}
	dir := dest
	comps := strings.Split(rel, "/")
	for _, c := range comps[:len(comps)-1] {
		dir = filepath.Join(dir, c)
		fi, err := os.Lstat(dir)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			if err := os.Mkdir(dir, 0o755); err != nil {
				return nil, err
			}
		case err != nil:
			return nil, err
		case !fi.IsDir():
			return nil, fmt.Errorf("%w: %s is not a directory (symlink or file in the way)", ErrPath, dir)
		}
	}
	full := filepath.Join(dir, comps[len(comps)-1])
	if fi, err := os.Lstat(full); err == nil && !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: %s exists and is not a regular file", ErrPath, full)
	}
	beforeOpen(full)
	// No O_TRUNC at the open: a file swapped in after the Lstat (a hard link to
	// another file, say) must not lose its content before it is judged.
	f, err := os.OpenFile(full, os.O_WRONLY|os.O_CREATE|noFollow, mode)
	if err != nil {
		return nil, err
	}
	// The judgement is made on the descriptor: a FIFO or a device swapped in
	// after the Lstat above is refused, not written to, and neither is a file
	// with other links (it is another path's content).
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		f.Close()
		return nil, fmt.Errorf("%w: %s is not a regular file", ErrPath, full)
	}
	if hardLinked(fi) {
		f.Close()
		return nil, fmt.Errorf("%w: %s has more than one link", ErrPath, full)
	}
	if err := truncate(f); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// ExtractTar unpacks a tar of regular files under dest. A name failing CleanRel
// or the allow predicate, a non-regular entry, or a breach of maxFiles/maxBytes
// is an error and nothing further is written. It returns the names written.
func ExtractTar(r io.Reader, dest string, maxFiles int, maxBytes int64, allow func(rel string) bool) ([]string, error) {
	return ExtractTarSkip(r, dest, maxFiles, maxBytes, allow, nil)
}

// entryBound is the most headers (files, directories, skipped entries) a tar may
// hold when it may hold maxFiles files.
func entryBound(maxFiles int) int {
	return 4*maxFiles + 64
}

// ExtractTarSkip is ExtractTar with a skip predicate: an entry that passed
// every check and for which skip is true is left unwritten, not an error (its
// body is discarded and it counts toward no limit).
func ExtractTarSkip(r io.Reader, dest string, maxFiles int, maxBytes int64, allow, skip func(rel string) bool) ([]string, error) {
	tr := tar.NewReader(r)
	var names []string
	var total int64
	// Directory and skipped entries write nothing and count toward no other
	// limit, so a stream of them is bounded here: each header is read in full.
	maxEntries := entryBound(maxFiles)
	for entries := 0; ; {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return names, nil
		}
		if err != nil {
			return names, err
		}
		if entries++; entries > maxEntries {
			return names, fmt.Errorf("%w: more than %d entries in the results", ErrLimit, maxEntries)
		}
		if h.Typeflag == tar.TypeDir {
			continue
		}
		if h.Typeflag != tar.TypeReg {
			return names, fmt.Errorf("%w: %q is not a regular file", ErrPath, h.Name)
		}
		if _, err := CleanRel(h.Name); err != nil {
			return names, err
		}
		if allow != nil && !allow(h.Name) {
			return names, fmt.Errorf("%w: %q is not an allowed result path", ErrPath, h.Name)
		}
		if skip != nil && skip(h.Name) {
			continue
		}
		if len(names) >= maxFiles {
			return names, fmt.Errorf("%w: more than %d result files", ErrLimit, maxFiles)
		}
		if h.Size < 0 || total+h.Size > maxBytes {
			return names, fmt.Errorf("%w: results exceed %d bytes", ErrLimit, maxBytes)
		}
		mode := fs.FileMode(0o644)
		if h.Mode&0o111 != 0 {
			mode = 0o755
		}
		f, err := SafeCreate(dest, h.Name, mode)
		if err != nil {
			return names, err
		}
		n, err := io.Copy(f, io.LimitReader(tr, h.Size))
		if err = errors.Join(err, f.Close()); err != nil {
			return names, err
		}
		total += n
		names = append(names, h.Name)
	}
}

// FindModuleRoot returns the nearest directory at or above dir holding go.mod.
func FindModuleRoot(dir string) (string, error) {
	// The loop ends when Dir stops changing the path, at the root.
	for d, prev := dir, ""; d != prev; d, prev = filepath.Dir(d), d {
		if fi, err := os.Stat(filepath.Join(d, "go.mod")); err == nil && fi.Mode().IsRegular() {
			return d, nil
		}
	}
	return "", fmt.Errorf("no go.mod in %s or above", dir)
}
