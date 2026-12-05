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
			if err := removeWritable(u.path); err != nil && first == nil {
				first = err
			}
			continue
		}
		kept = append(kept, u)
		total += u.size
	}
	if maxBytes <= 0 || total <= maxBytes {
		return first
	}
	sort.Slice(kept, func(i, j int) bool { return kept[i].mod.Before(kept[j].mod) })
	for _, u := range kept {
		if total <= maxBytes {
			break
		}
		if err := removeWritable(u.path); err != nil {
			if first == nil {
				first = err
			}
			continue
		}
		total -= u.size
	}
	return first
}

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
	_ = filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if entries++; entries > maxTreeEntries {
			size = math.MaxInt64
			return fs.SkipAll
		}
		if fi, err := d.Info(); err == nil {
			if !d.IsDir() {
				n, id, linked := fileUsage(fi)
				if linked {
					if seen[id] {
						n = 0
					}
					seen[id] = true
				}
				if n > math.MaxInt64-size {
					size = math.MaxInt64
				} else {
					size += n
				}
			}
			if fi.ModTime().After(mod) {
				mod = fi.ModTime()
			}
		}
		return nil
	})
	return size, mod
}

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
