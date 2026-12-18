package agent

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// The go command trims its build cache (GOCACHE, base/gocache) by age only:
// entries unused for five days go, and the scan runs at most once a day
// (cmd/go/internal/cache: trimLimit, trimInterval). A host that builds a lot
// holds five days of entries however full its disk is: go-fleettools/offload#9
// measured a 12 GiB cache on a 20 GiB root disk. The pressure trim below is the
// missing bound: when the free space is under a target, the oldest entries go
// until it is met.

// pressureMaxEntries bounds the list one pressure trim holds in memory; a cache
// with more entries is trimmed from the entries listed, and the next GC goes on.
var pressureMaxEntries = 1 << 20

// pressureBudget bounds the wall time of one pressure trim, listing included: it
// runs inside the run that triggered the GC, which waits for it.
var pressureBudget = 30 * time.Second

// afterGoCacheList, when set, runs between the listing and the removals. Tests
// use it to swap a cache directory for a symlink in that window.
var afterGoCacheList func()

// goCacheEntry is one build cache entry: a file <hash>-a (action index) or
// <hash>-d (data), or a directory <hash>-d (an executable output).
type goCacheEntry struct {
	sub, name string // the two-hex subdirectory and the entry in it
	path      string
	mod       time.Time
}

// listGoCache lists the entries of a build cache the way the go command does:
// the 256 two-hex-digit subdirectories, names ending in -a or -d. It goes
// through root, which refuses any path that leaves it, and nothing is followed:
// a subdirectory or an entry that is a symlink (a run planted it) is skipped.
// cut says the deadline stopped the listing.
func listGoCache(root *os.Root, deadline time.Time) (es []goCacheEntry, cut bool) {
	for i := 0; i < 256 && len(es) < pressureMaxEntries; i++ {
		if !budgetNow().Before(deadline) {
			return es, true
		}
		sub := fmt.Sprintf("%02x", i)
		if fi, err := root.Lstat(sub); err != nil || !fi.IsDir() {
			continue
		}
		sr, err := root.OpenRoot(sub)
		if err != nil {
			continue
		}
		ents, _ := fs.ReadDir(sr.FS(), ".")
		sr.Close()
		for _, e := range ents {
			name := e.Name()
			if !strings.HasSuffix(name, "-a") && !strings.HasSuffix(name, "-d") {
				continue
			}
			if t := e.Type(); !(t.IsRegular() || t.IsDir()) { // a symlink reports its own type
				continue
			}
			fi, err := e.Info()
			if err != nil {
				continue
			}
			es = append(es, goCacheEntry{sub, name, filepath.Join(root.Name(), sub, name), fi.ModTime()})
			if len(es) >= pressureMaxEntries {
				break
			}
		}
	}
	return es, false
}

// goCacheEntries lists the entries under the cache directory root, or none when
// it cannot be opened.
func goCacheEntries(root string) []goCacheEntry {
	r, err := os.OpenRoot(root)
	if err != nil {
		return nil
	}
	defer r.Close()
	es, _ := listGoCache(r, time.Now().Add(time.Hour))
	return es
}

// treeRemover removes trees inside an os.Root, post-order, under a deadline.
//
// Every directory is given mode 0700 before it is listed (the go command makes
// an executable entry's tree, and the module cache, read-only), its contents are
// removed, then the directory itself, so whatever a run has finished is gone for
// good: a run cut by the deadline leaves a SMALLER tree, and the next run starts
// from what is left. A tree of any depth is therefore removed after a bounded
// number of cut runs (offload#30). The deadline is read before each unlink and
// only after the first one of the run, so a run always makes progress, whatever
// its budget. Descending, listing and chmod'ing are not counted: one descent
// costs at most one open per level, and the cut is meant for the unlinking.
//
// It descends with one os.Root per level, so every step is relative to an open
// directory and the cost of a step does not depend on the depth. That holds one
// descriptor per level for the length of the descent; a level that cannot be
// opened (the process is out of descriptors, or the directory went away) is
// removed by Root.RemoveAll instead, which finishes but cannot be interrupted
// and, on darwin, takes about the square of the depth of what it removes.
type treeRemover struct {
	deadline time.Time
	removed  int // unlinks done by this run
}

// remove removes name from r, a directory with everything in it or any other
// kind of entry itself (a symlink is unlinked, never followed). It stays inside
// r. It returns errBudget when the deadline is spent. Any other error is held
// back until the siblings were tried, and the directory that holds it stays.
func (w *treeRemover) remove(r *os.Root, name string) error {
	fi, err := r.Lstat(name)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	if !fi.IsDir() {
		return w.unlink(r, name)
	}
	_ = r.Chmod(name, 0o700)
	sr, err := openSubRoot(r, name)
	if err != nil {
		return r.RemoveAll(name)
	}
	ents, _ := fs.ReadDir(sr.FS(), ".")
	var first error
	for _, e := range ents {
		if err := w.remove(sr, e.Name()); err != nil {
			if errors.Is(err, errBudget) {
				sr.Close()
				return err
			}
			if first == nil {
				first = err
			}
		}
	}
	sr.Close()
	if first != nil {
		return first
	}
	return w.unlink(r, name)
}

// unlink removes one file, symlink or empty directory, unless the deadline is
// spent and this run already did its share.
func (w *treeRemover) unlink(r *os.Root, name string) error {
	if w.removed > 0 && !budgetNow().Before(w.deadline) {
		return errBudget
	}
	if err := r.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	w.removed++
	return nil
}

// budgetNow is the ONE clock of the trim budgets (the pressure trim's deadline,
// its listing, the check between entries, and the walks inside one entry):
// reading two clocks against one deadline lets their drift decide the budget
// (offload#31: a stepped test clock against time.Now() flaked). Tests substitute one
// that advances by itself, to stop a walk at a known number of steps.
var budgetNow = time.Now

// openSubRoot opens a directory below r; a seam, because the failure of an open
// right after a successful chmod (a race, a descriptor limit) cannot be made on
// demand.
var openSubRoot = func(r *os.Root, name string) (*os.Root, error) { return r.OpenRoot(name) }

// removeGoCacheEntry removes one listed entry through root: the subdirectory is
// opened afresh under root (a path that now leaves root, or a subdirectory
// that became a symlink, is refused), and the entry is removed from it.
func removeGoCacheEntry(root *os.Root, e goCacheEntry, deadline time.Time) error {
	if fi, err := root.Lstat(e.sub); err != nil || !fi.IsDir() {
		return fmt.Errorf("gocache %s: not a directory any more, left alone", e.sub)
	}
	sr, err := root.OpenRoot(e.sub)
	if err != nil {
		return err
	}
	defer sr.Close()
	w := treeRemover{deadline: deadline}
	return w.remove(sr, e.name)
}

// trimGoCachePressure removes build cache entries, oldest modification time
// first (the go command stamps an entry on each use, so this is least recently
// used first), until the free space under base reaches target or the cache is
// empty. It does nothing when free already does. It must run while no run is
// live (see Serve: maybeGC calls it through whileIdle, which holds every core
// lock), because a run reads the cache for as long as it lives. A cache root
// that is a symlink is refused; every removal goes through an os.Root on the
// cache, so a directory swapped for a link after the listing is not followed.
// A removal error is collected and the trim goes on; a free-space re-read that
// fails stops it, because removing blind could empty the cache.
func trimGoCachePressure(base string, free func(string) (uint64, error), target int64) error {
	if target <= 0 {
		return nil
	}
	deadline := budgetNow().Add(pressureBudget)
	got, err := free(base)
	if err != nil {
		return fmt.Errorf("free space of %s: %w", base, err)
	}
	if got >= uint64(target) {
		return nil
	}
	if err := realChain(base, "gocache"); err != nil {
		return err
	}
	root, err := os.OpenRoot(filepath.Join(base, "gocache"))
	if err != nil {
		return err
	}
	defer root.Close()
	es, cut := listGoCache(root, deadline)
	sort.Slice(es, func(i, j int) bool {
		if !es[i].mod.Equal(es[j].mod) {
			return es[i].mod.Before(es[j].mod)
		}
		return es[i].path < es[j].path
	})
	if afterGoCacheList != nil {
		afterGoCacheList()
	}
	errs := []error{}
	if cut {
		errs = append(errs, errBudget)
	}
	// The deadline is not read before the first entry: a run whose listing spent
	// the budget after finding an entry still removes something from it (the
	// first unlink of an entry is never refused, see treeRemover), so every run
	// that lists an entry makes progress.
	for i, e := range es {
		if i > 0 && !budgetNow().Before(deadline) {
			if !cut {
				errs = append(errs, errBudget)
			}
			break
		}
		if err := removeGoCacheEntry(root, e, deadline); err != nil {
			if errors.Is(err, errBudget) { // spent inside one entry: what was removed stays removed, and the budget is the trim's, so the rest waits for the next GC
				if !cut {
					errs = append(errs, err)
				}
				break
			}
			errs = append(errs, err)
			continue
		}
		got, err := free(base)
		if err != nil {
			errs = append(errs, fmt.Errorf("free space of %s: %w", base, err))
			break
		}
		if got >= uint64(target) {
			break
		}
	}
	return errors.Join(errs...)
}

var errBudget = errors.New("gocache pressure trim: time budget spent, the next GC goes on")
