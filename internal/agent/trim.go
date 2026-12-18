package agent

import (
	"errors"
	"fmt"
	"io/fs"
	"math"
	"math/bits"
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
	var total sizeSum
	kept := units[:0:0]
	for _, u := range units {
		if maxAge > 0 && now.Sub(u.mod) > maxAge {
			if err := removeTree(u.path); err != nil && first == nil {
				first = err
			}
			continue
		}
		kept = append(kept, u)
		total.add(u.size)
	}
	if maxBytes <= 0 || !total.over(maxBytes) {
		return first
	}
	sort.Slice(kept, func(i, j int) bool { return evictsBefore(kept[i].size, kept[i].mod, kept[j].size, kept[j].mod) })
	for _, u := range kept {
		if !total.over(maxBytes) {
			break
		}
		if err := removeTree(u.path); err != nil {
			if first == nil {
				first = err
			}
			continue
		}
		total.sub(u.size)
	}
	return first
}

// sizeSum is a running total of sizes that neither wraps nor loses what an
// eviction subtracts. A size of math.MaxInt64 is "unknown, over any cap"
// (a tree the walk could not bound): it is counted apart, and the total is over
// every cap until it is removed. The rest is summed exactly in 128 bits.
type sizeSum struct {
	hi, lo uint64
	sat    int
}

func (s *sizeSum) add(size int64) {
	if size == math.MaxInt64 {
		s.sat++
		return
	}
	var c uint64
	s.lo, c = bits.Add64(s.lo, uint64(max(size, 0)), 0)
	s.hi += c
}

func (s *sizeSum) sub(size int64) {
	if size == math.MaxInt64 {
		s.sat--
		return
	}
	var b uint64
	s.lo, b = bits.Sub64(s.lo, uint64(max(size, 0)), 0)
	s.hi -= b
}

func (s *sizeSum) over(max int64) bool {
	return s.sat > 0 || s.hi > 0 || s.lo > uint64(max)
}

// evictsBefore orders evictions: an unbounded tree first (it alone keeps the
// total over the cap), then the oldest.
func evictsBefore(sizeA int64, modA time.Time, sizeB int64, modB time.Time) bool {
	if satA, satB := sizeA == math.MaxInt64, sizeB == math.MaxInt64; satA != satB {
		return satA
	}
	return modA.Before(modB)
}

// removeTree is removeWritable; tests substitute one that fails or watches.
var removeTree = removeWritable

// removeWritable removes a tree whose directories may be read-only (the module
// cache is created 0555).
//
// It removes bottom-up through an os.Root on the parent (see treeRemover), and
// stops after removeBudget with errBudget (offload#30: a path walk that
// resolved its whole path again at every level took 11 s at depth 500, and the
// trims run with every core lock held). What a run removed stays removed, so a
// tree cut by the budget is SMALLER and the next call goes on from there: a tree
// of any depth is gone after a bounded number of calls, each of which removes at
// least one entry. Callers: the module and fuzz cache trims (the unit is tried
// again by the next GC, and a cache unit missing, partial or present is a valid
// cache: the go command re-downloads what it lacks), and the removal of a
// finished run's directory (what is left is smaller, and the next
// call for the same path, from the age and size caps of a later GC, goes on).
func removeWritable(path string) error {
	fi, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	if !fi.IsDir() { // a file, or a link, which is removed and never followed
		return os.RemoveAll(path)
	}
	pr, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer pr.Close()
	w := treeRemover{deadline: budgetNow().Add(removeBudget)}
	return w.remove(pr, filepath.Base(path))
}

// removeBudget bounds one call of removeWritable.
var removeBudget = 30 * time.Second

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

// reportUnreadable records a directory the walk was not allowed to list; tests
// substitute one that collects.
var reportUnreadable = func(dir string) {
	fmt.Fprintf(os.Stderr, "offload: cannot list %s: its contents are not counted\n", dir)
}

// walkDir calls visit on every entry under dir (not dir itself), in listing
// batches. It returns false when visit does, or when the tree is deeper than
// maxTreeDepth. Symbolic links are visited, not followed.
func walkDir(dir string, depth int, visit func(os.FileInfo) error) bool {
	if depth >= maxTreeDepth {
		return false
	}
	f, err := openDir(dir)
	if err != nil {
		switch {
		case errors.Is(err, fs.ErrNotExist), notADir(err):
			// Removed since it was listed (a build deletes its temporary
			// directories while the walk runs), or replaced by a file, a FIFO
			// or a symlink: nothing is there to count, and nothing is opened
			// that could block.
			return true
		case errors.Is(err, fs.ErrPermission):
			// Its own blocks were counted by the caller; what it holds cannot be
			// listed, so it is not counted and the run is not killed for it. A
			// run that chmods a subdirectory to 000 hides its content from the
			// run-directory cap (README, "Limits").
			reportUnreadable(dir)
			return true
		}
		// Any other failure to OPEN (descriptors, I/O): the tree cannot be
		// measured and counts as over any cap. A failure while LISTING an open
		// directory is different: see the end of the loop.
		return false
	}
	defer f.Close()
	denied := false
	for {
		ents, err := listBatch(f, treeBatch)
		for _, e := range ents {
			fi, ierr := e.Info()
			if ierr != nil {
				switch {
				case errors.Is(ierr, fs.ErrNotExist), notADir(ierr):
					continue // removed since it was listed
				case errors.Is(ierr, fs.ErrPermission):
					// Listed but not searchable (mode 0400): the entries cannot be
					// measured. Same limit as an unlistable directory; recorded once.
					if !denied {
						denied = true
						reportUnreadable(dir)
					}
					continue
				}
				// Any other failure (a path too long for the system, I/O): the
				// entry cannot be measured, so the tree counts as over any cap.
				return false
			}
			if visit(fi) != nil {
				return false
			}
			if fi.IsDir() && !walkDir(filepath.Join(dir, e.Name()), depth+1, visit) {
				return false
			}
		}
		if err != nil { // io.EOF, or a read error (EIO): what was listed counts; the rest of that directory is not counted, as for an unlistable one (README, "Limits")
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
	_ = safeWalk(root, func(p string, d fs.DirEntry, err error) error {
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
	return append(modCacheUnits(root), modTrees(root)...)
}

// modCacheUnits lists the cache files of a module cache: cache/download files
// and cache/vcs repositories. Its caller has checked that cache and cache/vcs
// are real directories.
func modCacheUnits(root string) []cacheUnit {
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
	if ents, err := safeReadDir(vcsDir); err == nil {
		for _, e := range ents {
			if ext := filepath.Ext(e.Name()); ext == ".lock" || ext == ".info" {
				continue
			}
			p := filepath.Join(vcsDir, e.Name())
			size, mod := treeSize(p)
			us = append(us, cacheUnit{p, mod, size})
		}
	}
	return us
}

// modTrees lists the module trees, <module>@<version> under the cache root
// outside cache/. The walk never enters a symlink, so a cache/ the run turned
// into one costs the cache files only, never the trees.
func modTrees(root string) []cacheUnit {
	cacheDir := filepath.Join(root, "cache")
	var us []cacheUnit
	_ = safeWalk(root, func(p string, d fs.DirEntry, err error) error {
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
		// A link the run planted at cache/ or cache/vcs refuses the cache files
		// only: the module trees beside it are still trimmed, so one link cannot
		// switch the cap off for every later run.
		root := filepath.Join(base, "gomod")
		if err := realChain(base, "gomod"); err != nil {
			errs = append(errs, err)
		} else {
			us := modTrees(root)
			if err := realChain(base, "gomod", "cache", "vcs"); err != nil {
				errs = append(errs, err)
			} else {
				us = append(modCacheUnits(root), us...)
			}
			errs = append(errs, trimUnits(us, now, p.ModAge, p.ModMax))
		}
	}
	if p.FuzzMax > 0 || p.FuzzAge > 0 {
		if err := realChain(base, "gocache", "fuzz"); err != nil {
			errs = append(errs, err)
		} else {
			errs = append(errs, trimUnits(fileUnits(filepath.Join(base, "gocache", "fuzz")), now, p.FuzzAge, p.FuzzMax))
		}
	}
	if p.FreeTarget > 0 && p.Free != nil {
		// After the age trims above, which may already have freed enough.
		errs = append(errs, trimGoCachePressure(base, p.Free, p.FreeTarget))
	}
	return errors.Join(errs...)
}

// realChain refuses a cache root that a run turned into a symlink: openDir's
// O_NOFOLLOW guards the last component only, so a listing of base/gomod/cache/vcs
// through a base/gomod/cache that is a link would walk, measure and delete
// outside base. Each component below base is lstat'd; one that exists and is not
// a real directory refuses the whole root (a missing one is fine: nothing to trim).
func realChain(base string, rel ...string) error {
	cur := base
	for _, c := range rel {
		cur = filepath.Join(cur, c)
		fi, err := os.Lstat(cur)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return nil
		case err != nil:
			return err
		case !fi.IsDir():
			return fmt.Errorf("%s is not a real directory (a symlink or a file): the cache under it is not trimmed", cur)
		}
	}
	return nil
}
