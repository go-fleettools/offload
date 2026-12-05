package agent

import (
	"errors"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Bounds of the two caches Go itself never trims on the host: the module cache
// (GOMODCACHE, base/gomod) and the fuzz corpus cache (base/gocache/fuzz). The
// build cache (the rest of GOCACHE) is trimmed by the go command.
const (
	DefaultModMax  int64         = 8 << 30
	DefaultModAge  time.Duration = 60 * 24 * time.Hour
	DefaultFuzzMax int64         = 2 << 30
	DefaultFuzzAge time.Duration = 30 * 24 * time.Hour
)

// cacheUnit is the smallest thing trimmed: a downloaded module tree (removing
// half of one would corrupt it) or a single cache file.
type cacheUnit struct {
	path string
	mod  time.Time
	size int64
}

// trimUnits removes units older than maxAge, then the oldest ones until the
// rest fits in maxBytes. A zero bound disables that bound. It returns the first
// error and keeps going.
func trimUnits(units []cacheUnit, now time.Time, maxAge time.Duration, maxBytes int64) error {
	var first error
	var total int64
	kept := units[:0:0]
	for _, u := range units {
		if maxAge > 0 && now.Sub(u.mod) > maxAge {
			if err := removeTree(u.path); err != nil && first == nil {
				first = err
			}
			continue
		}
		kept = append(kept, u)
		total = addSat(total, u.size)
	}
	if maxBytes <= 0 || total <= maxBytes {
		return first
	}
	sort.Slice(kept, func(i, j int) bool { return kept[i].mod.Before(kept[j].mod) })
	for _, u := range kept {
		if total <= maxBytes {
			break
		}
		if err := removeTree(u.path); err != nil {
			if first == nil {
				first = err
			}
			continue
		}
		total -= u.size
	}
	return first
}

// removeTree is removeWritable; tests substitute one that fails or watches.
var removeTree = removeWritable

// removeWritable removes a tree whose directories may be read-only (the module
// cache is created 0555).
func removeWritable(path string) error {
	_ = filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			_ = os.Chmod(p, 0o700)
		}
		return nil
	})
	return os.RemoveAll(path)
}

// maxTreeEntries bounds the walk of one tree; a tree with more entries reports
// the largest size, so every cap reads it as over.
var maxTreeEntries = 1 << 22

// treeSize is the disk space a tree occupies (allocated blocks, a hard-linked
// file once), saturating at math.MaxInt64, and the latest mtime in it. A tree
// of more than maxTreeEntries entries is reported as maximal.
func treeSize(root string) (size int64, mod time.Time) {
	seen := map[fileID]bool{}
	entries := 0
	visit := func(fi os.FileInfo) error {
		if entries++; entries > maxTreeEntries {
			size = math.MaxInt64
			return fs.SkipAll
		}
		n, id, linked := fileUsage(fi)
		if linked && !fi.IsDir() { // a directory's link count is its subdirectories
			if seen[id] {
				n = 0
			}
			seen[id] = true
		}
		size = addSat(size, n)
		if fi.ModTime().After(mod) {
			mod = fi.ModTime()
		}
		return nil
	}
	if fi, err := os.Lstat(root); err == nil {
		if visit(fi) != nil || (fi.IsDir() && !walkDir(root, 0, visit)) {
			size = math.MaxInt64
		}
	}
	return size, mod
}

// addSat is the only way a size is added to a running total: it saturates at
// math.MaxInt64 instead of wrapping negative, which would read as "under the
// cap". TestSizesAreSummedWithAddSat fails on any other `+=` over a size.
func addSat(a, b int64) int64 {
	if b <= 0 {
		return a
	}
	if a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}

// treeBatch and maxTreeDepth bound what one directory costs the walk: its
// listing is read treeBatch entries at a time (a directory of millions of
// files never sits in memory whole) and one descriptor is held per level.
var (
	treeBatch    = 256
	maxTreeDepth = 128
)

// walkDir calls visit on every entry under dir (not dir itself), in listing
// batches. It returns false when visit does, or when the tree is deeper than
// maxTreeDepth. Symbolic links are visited, not followed.
func walkDir(dir string, depth int, visit func(os.FileInfo) error) bool {
	if depth >= maxTreeDepth {
		return false
	}
	f, err := os.Open(dir)
	if err != nil {
		// A directory that cannot be read cannot be measured: it counts as
		// over any cap (a run could otherwise hide a large tree behind chmod 000).
		return false
	}
	defer f.Close()
	for {
		ents, err := listBatch(f, treeBatch)
		for _, e := range ents {
			fi, ierr := e.Info()
			if ierr != nil {
				continue
			}
			if visit(fi) != nil {
				return false
			}
			if fi.IsDir() && !walkDir(filepath.Join(dir, e.Name()), depth+1, visit) {
				return false
			}
		}
		if err != nil { // io.EOF, or a read error: what was listed counts
			return true
		}
		if len(ents) == 0 {
			// ReadDir(n>0) answers io.EOF, never an empty batch with no error:
			// a listing that does would be read forever, so it counts as over any cap.
			return false
		}
	}
}

// listBatch reads one batch of a directory listing; a seam for the test of a
// listing that never ends.
var listBatch = func(f *os.File, n int) ([]os.DirEntry, error) { return f.ReadDir(n) }

// fileUnits lists every regular file under root.
func fileUnits(root string) []cacheUnit {
	var us []cacheUnit
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if fi, err := d.Info(); err == nil && fi.Mode().IsRegular() {
			us = append(us, cacheUnit{p, fi.ModTime(), fi.Size()})
		}
		return nil
	})
	return us
}

// modUnits lists the module trees (<module>@<version> directly under the cache
// root, GOMODCACHE) and the cache files (cache/download, cache/vcs) of a
// module cache.
func modUnits(root string) []cacheUnit {
	cacheDir := filepath.Join(root, "cache")
	vcsDir := filepath.Join(cacheDir, "vcs")
	var us []cacheUnit
	for _, u := range fileUnits(cacheDir) {
		if !strings.HasPrefix(u.path, vcsDir+string(filepath.Separator)) {
			us = append(us, u)
		}
	}
	// Each cache/vcs/<hash> is one bare git repository: cutting single packs or
	// objects out of it corrupts it, so it goes whole or stays. The tiny
	// <hash>.info and <hash>.lock files beside it are left alone.
	if ents, err := os.ReadDir(vcsDir); err == nil {
		for _, e := range ents {
			if ext := filepath.Ext(e.Name()); ext == ".lock" || ext == ".info" {
				continue
			}
			p := filepath.Join(vcsDir, e.Name())
			size, mod := treeSize(p)
			us = append(us, cacheUnit{p, mod, size})
		}
	}
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() || p == root {
			return nil
		}
		if p == cacheDir {
			return fs.SkipDir
		}
		if strings.Contains(d.Name(), "@") {
			size, mod := treeSize(p)
			us = append(us, cacheUnit{p, mod, size})
			return fs.SkipDir
		}
		return nil
	})
	return us
}

// trimCaches applies the cache bounds of p under base.
func trimCaches(base string, now time.Time, p GCPolicy) error {
	var errs []error
	if p.ModMax > 0 || p.ModAge > 0 {
		errs = append(errs, trimUnits(modUnits(filepath.Join(base, "gomod")), now, p.ModAge, p.ModMax))
	}
	if p.FuzzMax > 0 || p.FuzzAge > 0 {
		errs = append(errs, trimUnits(fileUnits(filepath.Join(base, "gocache", "fuzz")), now, p.FuzzAge, p.FuzzMax))
	}
	return errors.Join(errs...)
}
