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
// treat it as a live run when it has no lock file: two refresh periods, so one
// missed tick is tolerated.
const runLive = 2 * runKeepEvery

// runLockName is the file every run holds an exclusive flock on for its whole
// life, inside its run directory. GC takes it without blocking: a held lock is
// a live run, however old or quiet its directory looks; a free one is a run
// that ended or crashed (the kernel drops the lock with the process).
const runLockName = ".run.lock"

// runLockGrace covers the instant between a run creating its lock file and
// locking it, during which GC could take the lock first: a free lock file
// younger than this is treated as live.
const runLockGrace = time.Minute

// DefaultRunMax is the byte cap on runs/ that GC enforces on finished (or
// crashed) run directories.
const DefaultRunMax int64 = 8 << 30

// DefaultRunDirMax is the byte cap on ONE live run directory: a run that grows
// past it is stopped (exit 76), the way --max-output-mb stops one that prints
// too much. Half of DefaultRunMax, so one runaway run cannot by itself exceed
// the cap that GC enforces on all of runs/. It is a soft cap: the directory is
// polled every 5 s, so a run can overshoot it by what it writes in that time
// (about 10 s with the walk itself).
const DefaultRunDirMax = DefaultRunMax / 2

// runHeld reports whether the run directory dir belongs to a live run. If it
// does not, release must be called when the caller is done with the directory:
// until then the lock is held, so a run cannot start using it meanwhile.
//
// The lock is the authority. The mtime rule (touched within runLive) is only
// the fallback for a directory with no lock file, or one whose lock cannot be
// taken: a run directory is created a moment before its lock file, and a run
// of an agent older than v0.2.2 holds none (keepFresh still refreshes the
// mtime for those).
var tryFlock = flockNB

// takeRunLock is lockOrRemove; tests substitute a failing one.
var takeRunLock = lockOrRemove

// blockingLock is lockBlocking; tests substitute one that creates the file and
// fails.
var blockingLock = lockBlocking

// lockOrRemove is lockBlocking, but a failure leaves no lock file behind.
// Taking the lock created the file; left unlocked it would make runHeld judge
// the run by the lock (free, older than the grace) and evict a live run. With
// the file gone the mtime fallback really applies.
func lockOrRemove(path string, limit time.Duration) (*lock, error) {
	k, err := blockingLock(path, limit)
	if err != nil {
		k.release()
		_ = os.Remove(path)
	}
	return k, err
}

// openLock is openLockFile; tests substitute one that fails after returning a
// usable file.
var openLock = openLockFile

// openRegularLock opens a lock file without following a symlink or blocking
// on a FIFO, and returns nil unless it is a regular file: a planted FIFO or
// device is not a lock.
func openRegularLock(path string) *os.File {
	f, err := openLock(path)
	if err != nil {
		return nil
	}
	// The regular-file and single-link judgements are made once, on the
	// descriptor, by safeOpen (wantSole).
	return f
}

func runHeld(dir string, mod, now time.Time) (held bool, release func()) {
	nop := func() {}
	f := openRegularLock(filepath.Join(dir, runLockName))
	if f == nil {
		return now.Sub(mod) <= runLive, nop
	}
	if err := tryFlock(f); err != nil {
		f.Close()
		if errors.Is(err, errLockHeld) {
			return true, nop
		}
		return now.Sub(mod) <= runLive, nop
	}
	if fi, err := f.Stat(); err != nil || now.Sub(fi.ModTime()) <= runLockGrace {
		f.Close()
		return true, nop
	}
	return false, func() { f.Close() }
}

// lockRun takes the lock of a run directory just created; a GC probing the
// directory at that instant holds it only briefly, so it retries.
func lockRun(dir string) *lock {
	k, err := takeRunLock(filepath.Join(dir, runLockName), 5*time.Second)
	if err != nil {
		return nil // no flock here (or an unreadable file): the mtime fallback applies
	}
	return k
}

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
		src, err := openRead(s.path(e.Hash))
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

	// The build cache is trimmed by age by the go command alone; when Free
	// reports less than FreeTarget bytes under base, the oldest entries of
	// base/gocache go until it does not (zero FreeTarget or nil Free: no bound).
	Free       func(path string) (uint64, error)
	FreeTarget int64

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
	ents, err := safeReadDir(runs)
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
			// A live run is never removed, however old its directory: its
			// lock is the proof, not the mtime.
			if held, release := runHeld(path, fi.ModTime(), now); !held {
				note(removeTree(path))
				release()
				continue
			}
		}
		if p.RunMax > 0 {
			size, _ := treeSize(path)
			kept = append(kept, runDir{path, fi.ModTime(), size})
		}
	}
	// Bound the SIZE of runs/, not only its age: a crash or a build that fills
	// the disk within RunAge would otherwise be kept for a day. Oldest first; a
	// directory whose run holds its lock (see runHeld) is skipped and never
	// evicted, so the cap can be exceeded while runs are live, never at the
	// cost of one of them.
	var runTotal sizeSum
	for _, r := range kept {
		runTotal.add(r.size)
	}
	if runTotal.over(p.RunMax) {
		sort.Slice(kept, func(i, j int) bool { return evictsBefore(kept[i].size, kept[i].mod, kept[j].size, kept[j].mod) })
		for _, r := range kept {
			if !runTotal.over(p.RunMax) {
				break
			}
			held, release := runHeld(r.path, r.mod, now)
			if held {
				continue
			}
			err := removeTree(r.path)
			release()
			if err != nil {
				note(err)
				continue
			}
			runTotal.sub(r.size)
		}
	}
	type obj struct {
		path string
		mod  time.Time
		size int64
	}
	var objs []obj
	var total sizeSum
	root := filepath.Join(base, "objects")
	note(safeWalk(root, func(path string, d fs.DirEntry, err error) error {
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
				total.add(fi.Size())
			}
		}
		return nil
	}))
	if total.over(p.ObjectMax) {
		sort.Slice(objs, func(i, j int) bool { return evictsBefore(objs[i].size, objs[i].mod, objs[j].size, objs[j].mod) })
		for _, o := range objs {
			if !total.over(p.ObjectMax) {
				break
			}
			if os.Remove(o.path) == nil {
				total.sub(o.size)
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
