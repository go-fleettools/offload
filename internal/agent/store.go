package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/go-fleettools/offload/internal/tree"
	"github.com/go-fleettools/offload/internal/wire"
)

// store is a content-addressed object store: a file lives at
// objects/<first two hex digits>/<sha256>. Runs get COPIES, never links, so a
// test that rewrites its input cannot corrupt the store.
type store struct{ dir string }

func (s store) path(hash string) string {
	return filepath.Join(s.dir, "objects", hash[:2], hash)
}

func (s store) has(hash string) bool {
	fi, err := os.Stat(s.path(hash))
	return err == nil && fi.Mode().IsRegular()
}

// tempFile is what put needs of a temporary file; tests substitute one whose
// Write or Close fails.
type tempFile interface {
	io.Writer
	io.Closer
	Name() string
}

var createTemp = func(dir, pattern string) (tempFile, error) { return os.CreateTemp(dir, pattern) }

// put stores data under hash after checking it really has that hash.
func (s store) put(hash string, data []byte) error {
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != hash {
		return fmt.Errorf("blob does not match its hash %s", hash)
	}
	p := s.path(hash)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	tmp, err := createTemp(filepath.Dir(p), ".part-*")
	if err != nil {
		return err
	}
	_, werr := tmp.Write(data)
	cerr := tmp.Close()
	if werr != nil || cerr != nil {
		os.Remove(tmp.Name())
		return errors.Join(werr, cerr)
	}
	if err := os.Rename(tmp.Name(), p); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return nil
}

// touch marks an object recently used.
func (s store) touch(hash string) {
	now := time.Now()
	_ = os.Chtimes(s.path(hash), now, now)
}

// runKeepEvery is how often a live run directory's mtime is refreshed; it is
// far below DefaultGC.RunAge.
const runKeepEvery = 30 * time.Minute

// runLive is how recently a run directory must have been touched for GC to
// treat it as a live run: two refresh periods, so one missed tick is tolerated.
const runLive = 2 * runKeepEvery

// DefaultRunMax is the byte cap on runs/ that GC enforces on finished (or
// crashed) run directories.
const DefaultRunMax int64 = 8 << 30

// keepFresh refreshes dir's mtime every period until the returned stop is called.
func keepFresh(dir string, period time.Duration) (stop func()) {
	quit := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(period)
		defer t.Stop()
		for {
			select {
			case <-quit:
				return
			case now := <-t.C:
				_ = os.Chtimes(dir, now, now)
			}
		}
	}()
	return func() {
		close(quit)
		<-done
	}
}

// materialize copies every manifest entry from the store into dest.
func (s store) materialize(m []wire.Entry, dest string) error {
	now := time.Now()
	for _, e := range m {
		src, err := os.Open(s.path(e.Hash))
		if err != nil {
			return fmt.Errorf("object for %s: %w", e.Path, err)
		}
		dst, err := tree.SafeCreate(dest, e.Path, fs.FileMode(e.Mode))
		if err != nil {
			src.Close()
			return err
		}
		// SafeCreate honours the umask; make the mode exact.
		_ = dst.Chmod(fs.FileMode(e.Mode))
		sum := sha256.New()
		n, err := io.Copy(io.MultiWriter(dst, sum), src)
		src.Close()
		cerr := dst.Close()
		if err := errors.Join(err, cerr); err != nil {
			return err
		}
		// A truncated or damaged object (a crash before the data reached the
		// disk) would fail every later run; drop it so the next request
		// uploads it again.
		if n != e.Size {
			_ = os.Remove(s.path(e.Hash))
			return fmt.Errorf("object for %s is %d bytes, manifest says %d", e.Path, n, e.Size)
		}
		if hex.EncodeToString(sum.Sum(nil)) != e.Hash {
			_ = os.Remove(s.path(e.Hash))
			return fmt.Errorf("object for %s is damaged (wrong hash); it was dropped, run again", e.Path)
		}
		_ = os.Chtimes(s.path(e.Hash), now, now) // recently used: GC keeps it
	}
	return nil
}

// GCPolicy bounds what the agent keeps between runs.
type GCPolicy struct {
	ObjectAge time.Duration // objects unused for this long go
	ObjectMax int64         // then oldest objects go until the store fits
	RunAge    time.Duration // leftover run directories (a crashed agent)
	RunMax    int64         // then oldest finished run directories go until runs/ fits (0: no bound)

	// Caches the go command never trims (zero disables a bound).
	ModMax, FuzzMax int64
	ModAge, FuzzAge time.Duration

	// Quiesce, when set, runs the cache trim for GC: it must call trim only
	// while no run can be using the caches (a run reads GOMODCACHE and the fuzz
	// cache for as long as it lives). Nil runs the trim at once.
	Quiesce func(trim func() error) error
}

// DefaultGC is the policy the agent applies.
var DefaultGC = GCPolicy{
	ObjectAge: 14 * 24 * time.Hour, ObjectMax: 4 << 30, RunAge: 24 * time.Hour, RunMax: DefaultRunMax,
	ModMax: DefaultModMax, ModAge: DefaultModAge, FuzzMax: DefaultFuzzMax, FuzzAge: DefaultFuzzAge,
}

// GC applies p under base. It is best effort: it returns the first error but
// keeps going.
func GC(base string, now time.Time, p GCPolicy) error {
	var first error
	note := func(err error) {
		if err != nil && first == nil {
			first = err
		}
	}
	runs := filepath.Join(base, "runs")
	ents, err := os.ReadDir(runs)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		note(err)
	}
	type runDir struct {
		path string
		mod  time.Time
		size int64
	}
	var kept []runDir
	for _, e := range ents {
		fi, err := e.Info()
		if err != nil {
			continue
		}
		path := filepath.Join(runs, e.Name())
		if now.Sub(fi.ModTime()) > p.RunAge {
			note(removeWritable(path))
		} else if p.RunMax > 0 {
			size, _ := treeSize(path)
			kept = append(kept, runDir{path, fi.ModTime(), size})
		}
	}
	// Bound the SIZE of runs/, not only its age: a crash or a build that fills
	// the disk within RunAge would otherwise be kept for a day. Oldest first; a
	// directory touched within runLive may belong to a live run (keepFresh
	// refreshes it every runKeepEvery) and is never evicted, so the cap can be
	// exceeded while runs are live, never at the cost of one of them.
	var runTotal int64
	for _, r := range kept {
		runTotal += r.size
	}
	if runTotal > p.RunMax {
		sort.Slice(kept, func(i, j int) bool { return kept[i].mod.Before(kept[j].mod) })
		for _, r := range kept {
			if runTotal <= p.RunMax {
				break
			}
			if now.Sub(r.mod) <= runLive {
				break // the rest are newer still
			}
			if err := removeWritable(r.path); err != nil {
				note(err)
				continue
			}
			runTotal -= r.size
		}
	}
	type obj struct {
		path string
		mod  time.Time
		size int64
	}
	var objs []obj
	var total int64
	root := filepath.Join(base, "objects")
	note(filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		// A file that vanished between the listing and this call is skipped.
		fi, err := d.Info()
		if err == nil {
			if now.Sub(fi.ModTime()) > p.ObjectAge || (len(d.Name()) > 5 && d.Name()[:5] == ".part" && now.Sub(fi.ModTime()) > time.Hour) {
				note(os.Remove(path))
			} else {
				objs = append(objs, obj{path, fi.ModTime(), fi.Size()})
				total += fi.Size()
			}
		}
		return nil
	}))
	if total > p.ObjectMax {
		sort.Slice(objs, func(i, j int) bool { return objs[i].mod.Before(objs[j].mod) })
		for _, o := range objs {
			if total <= p.ObjectMax {
				break
			}
			if os.Remove(o.path) == nil {
				total -= o.size
			}
		}
	}
	trim := func() error { return trimCaches(base, now, p) }
	if p.Quiesce != nil {
		note(p.Quiesce(trim))
	} else {
		note(trim())
	}
	return first
}
