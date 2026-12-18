package agent

import (
	"errors"
	"fmt"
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

// pressureBudget bounds the wall time of one pressure trim: it runs inside the
// run that triggered the GC, which waits for it.
var pressureBudget = 30 * time.Second

// goCacheEntry is one build cache entry: a file <hash>-a (action index) or
// <hash>-d (data), or a directory <hash>-d (an executable output).
type goCacheEntry struct {
	path string
	mod  time.Time
}

// goCacheEntries lists the entries of a build cache the way the go command
// does: the 256 two-hex-digit subdirectories, names ending in -a or -d. Nothing
// is followed: a subdirectory or an entry that is a symlink (a run planted it)
// is skipped, so nothing outside root is ever listed or removed.
func goCacheEntries(root string) []goCacheEntry {
	var es []goCacheEntry
	for i := 0; i < 256 && len(es) < pressureMaxEntries; i++ {
		sub := filepath.Join(root, fmt.Sprintf("%02x", i))
		if fi, err := os.Lstat(sub); err != nil || !fi.IsDir() {
			continue
		}
		ents, err := safeReadDir(sub)
		if err != nil && len(ents) == 0 {
			continue
		}
		for _, e := range ents {
			name := e.Name()
			if !strings.HasSuffix(name, "-a") && !strings.HasSuffix(name, "-d") {
				continue
			}
			fi, err := e.Info() // lstat: a symlink reports its own type
			if err != nil || !(fi.Mode().IsRegular() || fi.IsDir()) {
				continue
			}
			es = append(es, goCacheEntry{filepath.Join(sub, name), fi.ModTime()})
			if len(es) >= pressureMaxEntries {
				break
			}
		}
	}
	return es
}

// trimGoCachePressure removes build cache entries, oldest modification time
// first (the go command stamps an entry on each use, so this is least recently
// used first), until the free space under base reaches target or the cache is
// empty. It does nothing when free already does. It must run while no run is
// live (see Serve: maybeGC calls it through whileIdle, which holds every core
// lock), because a run reads the cache for as long as it lives. A cache root
// that is a symlink is refused; the first removal error is returned and the
// trim goes on.
func trimGoCachePressure(base string, free func(string) (uint64, error), target int64) error {
	if target <= 0 || free == nil {
		return nil
	}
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
	es := goCacheEntries(filepath.Join(base, "gocache"))
	sort.Slice(es, func(i, j int) bool {
		if !es[i].mod.Equal(es[j].mod) {
			return es[i].mod.Before(es[j].mod)
		}
		return es[i].path < es[j].path
	})
	var errs []error
	deadline := time.Now().Add(pressureBudget)
	for _, e := range es {
		if !time.Now().Before(deadline) {
			errs = append(errs, errors.New("gocache pressure trim: time budget spent, the next GC goes on"))
			break
		}
		if err := removeTree(e.path); err != nil {
			errs = append(errs, err)
			continue
		}
		if got, err := free(base); err == nil && got >= uint64(target) {
			break
		}
	}
	return errors.Join(errs...)
}
