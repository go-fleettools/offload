//go:build !windows

package agent

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/go-fleettools/offload/internal/wire"
)

// putEntry writes <base>/gocache/<sub>/<name> of size bytes, last used age ago.
func putEntry(t *testing.T, base, sub, name string, size int, age time.Duration) string {
	t.Helper()
	dir := filepath.Join(base, "gocache", sub)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, make([]byte, size), 0o644); err != nil {
		t.Fatal(err)
	}
	when := time.Now().Add(-age)
	if err := os.Chtimes(p, when, when); err != nil {
		t.Fatal(err)
	}
	return p
}

// cacheLeft lists the cache entries still there, as sub/name, sorted.
func cacheLeft(t *testing.T, base string) []string {
	t.Helper()
	var left []string
	for _, e := range goCacheEntries(filepath.Join(base, "gocache")) {
		rel, _ := filepath.Rel(filepath.Join(base, "gocache"), e.path)
		left = append(left, rel)
	}
	return left
}

// freeAs is a Free whose answer grows by the bytes of the entries removed from
// the build cache since it was made: start bytes free, plus what is gone.
func freeAs(t *testing.T, base string, start uint64) func(string) (uint64, error) {
	t.Helper()
	sum := func() uint64 {
		var n uint64
		for _, e := range goCacheEntries(filepath.Join(base, "gocache")) {
			if fi, err := os.Lstat(e.path); err == nil {
				n += uint64(fi.Size())
			}
		}
		return n
	}
	before := sum()
	return func(string) (uint64, error) { return start + before - sum(), nil }
}

func TestPressureTrimRemovesOldestUntilTheTargetIsMet(t *testing.T) {
	base := t.TempDir()
	// five 8 KiB entries, oldest first; 0 bytes free, target 24 KiB: three go.
	putEntry(t, base, "aa", "01-a", 8192, 50*time.Hour)
	putEntry(t, base, "bb", "02-d", 8192, 40*time.Hour)
	putEntry(t, base, "00", "03-a", 8192, 30*time.Hour)
	putEntry(t, base, "ff", "04-d", 8192, 20*time.Hour)
	putEntry(t, base, "aa", "05-a", 8192, 10*time.Hour)
	if err := trimGoCachePressure(base, freeAs(t, base, 0), 24576); err != nil {
		t.Fatal(err)
	}
	got := strings.Join(cacheLeft(t, base), " ")
	if got != "aa/05-a ff/04-d" {
		t.Fatalf("left %q, want the two most recently used (aa/05-a ff/04-d)", got)
	}
}

func TestPressureTrimDoesNothingWhenFreeIsEnough(t *testing.T) {
	base := t.TempDir()
	putEntry(t, base, "aa", "01-a", 8192, 50*time.Hour)
	free := func(string) (uint64, error) { return 24576, nil }
	if err := trimGoCachePressure(base, free, 24576); err != nil {
		t.Fatal(err)
	}
	if len(cacheLeft(t, base)) != 1 {
		t.Fatal("an entry was removed although the free space met the target")
	}
}

func TestPressureTrimEmptiesTheCacheWhenTheTargetIsOutOfReach(t *testing.T) {
	base := t.TempDir()
	putEntry(t, base, "aa", "01-a", 100, time.Hour)
	putEntry(t, base, "aa", "02-d", 100, 2*time.Hour)
	// Not entries: the go command's own bookkeeping and the fuzz corpus stay.
	keep := []string{
		putEntry(t, base, "", "trim.txt", 10, time.Hour),
		putEntry(t, base, "fuzz", "corpus-a", 10, time.Hour),
		putEntry(t, base, "aa", "notanentry", 10, time.Hour),
		putEntry(t, base, "zz", "x-a", 10, time.Hour), // not a two-hex-digit directory
	}
	never := func(string) (uint64, error) { return 0, nil }
	if err := trimGoCachePressure(base, never, 1<<40); err != nil {
		t.Fatal(err)
	}
	if left := cacheLeft(t, base); len(left) != 0 {
		t.Fatalf("entries left: %v", left)
	}
	for _, p := range keep {
		if _, err := os.Lstat(p); err != nil {
			t.Errorf("%s was removed: %v", p, err)
		}
	}
}

func TestPressureTrimRemovesAnExecutableEntryDirectory(t *testing.T) {
	base := t.TempDir()
	d := filepath.Join(base, "gocache", "ab", "x-d")
	if err := os.MkdirAll(filepath.Join(d, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d, "sub", "bin"), []byte("x"), 0o444); err != nil {
		t.Fatal(err)
	}
	// Go makes the contents of an executable entry read-only.
	if err := os.Chmod(filepath.Join(d, "sub"), 0o555); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(d, 0o555); err != nil {
		t.Fatal(err)
	}
	if err := trimGoCachePressure(base, func(string) (uint64, error) { return 0, nil }, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(d); err == nil {
		t.Fatal("an executable entry directory was kept")
	}
}

// A free-space reading that fails is not "zero free": nothing is removed.
func TestPressureTrimDoesNothingWhenFreeCannotBeRead(t *testing.T) {
	base := t.TempDir()
	putEntry(t, base, "aa", "01-a", 100, time.Hour)
	err := trimGoCachePressure(base, func(string) (uint64, error) { return 0, errors.New("EIO boom") }, 1<<40)
	if err == nil || !strings.Contains(err.Error(), "EIO boom") {
		t.Fatalf("err = %v", err)
	}
	if len(cacheLeft(t, base)) != 1 {
		t.Fatal("an unreadable filesystem was treated as a full one")
	}
}

func TestPressureTrimWithoutAPositiveTargetIsOff(t *testing.T) {
	base := t.TempDir()
	putEntry(t, base, "aa", "01-a", 100, time.Hour)
	zero := func(string) (uint64, error) { return 0, nil }
	for _, target := range []int64{0, -1} { // a negative one must not wrap to a huge uint64
		if err := trimGoCachePressure(base, zero, target); err != nil || len(cacheLeft(t, base)) != 1 {
			t.Fatalf("target %d: err %v, entries %v", target, err, cacheLeft(t, base))
		}
	}
}

// A policy with a target but no reader (nothing can say how full the disk is)
// leaves the cache alone.
func TestGCWithATargetButNoReaderLeavesTheCache(t *testing.T) {
	base := t.TempDir()
	putEntry(t, base, "aa", "01-a", 100, 3*time.Hour)
	if err := GC(base, time.Now(), GCPolicy{FreeTarget: 1 << 40}); err != nil {
		t.Fatal(err)
	}
	if len(cacheLeft(t, base)) != 1 {
		t.Fatal("the cache was trimmed without a free-space reader")
	}
}

// Nothing is followed out of the cache: a cache subdirectory, an entry and the
// cache root itself may each be a link a run planted.
func TestPressureTrimNeverFollowsASymlinkOutOfTheCache(t *testing.T) {
	out := t.TempDir()
	victim := filepath.Join(out, "victim-a")
	if err := os.WriteFile(victim, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	zero := func(string) (uint64, error) { return 0, nil }

	base := t.TempDir()
	root := filepath.Join(base, "gocache")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(out, filepath.Join(root, "ab")); err != nil { // subdirectory
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "cd"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(root, "cd", "link-a")); err != nil { // entry
		t.Fatal(err)
	}
	if err := trimGoCachePressure(base, zero, 1<<40); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(victim); err != nil || string(b) != "keep" {
		t.Fatalf("a file outside the cache was touched: %q %v", b, err)
	}
	// Skipped, not removed: the links themselves are still there (a trim that
	// listed them would unlink them).
	for _, l := range []string{filepath.Join(root, "ab"), filepath.Join(root, "cd", "link-a")} {
		if fi, err := os.Lstat(l); err != nil || fi.Mode()&os.ModeSymlink == 0 {
			t.Errorf("%s was not left alone: %v", l, err)
		}
	}
	if es := goCacheEntries(root); len(es) != 0 {
		t.Errorf("a symlink was listed as an entry: %v", es)
	}

	// The cache root as a link: refused, and the target kept.
	base2 := t.TempDir()
	if err := os.Symlink(out, filepath.Join(base2, "gocache")); err != nil {
		t.Fatal(err)
	}
	if err := trimGoCachePressure(base2, zero, 1<<40); err == nil {
		t.Fatal("a symlinked cache root was trimmed")
	}
	if _, err := os.Lstat(victim); err != nil {
		t.Fatalf("a file behind the cache root link was removed: %v", err)
	}
}

func TestPressureTrimStopsAtItsTimeBudget(t *testing.T) {
	old := pressureBudget
	pressureBudget = -time.Second // already spent
	defer func() { pressureBudget = old }()
	base := t.TempDir()
	putEntry(t, base, "aa", "01-a", 100, time.Hour)
	err := trimGoCachePressure(base, func(string) (uint64, error) { return 0, nil }, 1<<40)
	if err == nil || !strings.Contains(err.Error(), "budget") {
		t.Fatalf("err = %v, want the budget note", err)
	}
	if len(cacheLeft(t, base)) != 1 {
		t.Fatal("an entry was removed after the budget was spent")
	}
}

func TestGoCacheEntriesAreBoundedInNumber(t *testing.T) {
	old := pressureMaxEntries
	pressureMaxEntries = 3
	defer func() { pressureMaxEntries = old }()
	base := t.TempDir()
	for i := 0; i < 10; i++ {
		putEntry(t, base, fmt.Sprintf("%02x", i), "e-a", 1, time.Hour)
		putEntry(t, base, fmt.Sprintf("%02x", i), "f-d", 1, time.Hour)
	}
	if n := len(goCacheEntries(filepath.Join(base, "gocache"))); n != 3 {
		t.Fatalf("listed %d entries, the bound is 3", n)
	}
}

// The age trims run first, and the pressure trim only goes on if they were not
// enough: GC wires the two through trimCaches.
func TestGCTrimsTheBuildCacheUnderPressure(t *testing.T) {
	base := t.TempDir()
	putEntry(t, base, "aa", "01-a", 8192, 3*time.Hour)
	putEntry(t, base, "bb", "02-a", 8192, time.Hour)
	p := GCPolicy{Free: freeAs(t, base, 0), FreeTarget: 8192}
	if err := GC(base, time.Now(), p); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(cacheLeft(t, base), " "); got != "bb/02-a" {
		t.Fatalf("left %q", got)
	}
	// No target: the cache is not touched.
	putEntry(t, base, "cc", "03-a", 8192, 5*time.Hour)
	if err := GC(base, time.Now(), GCPolicy{Free: freeAs(t, base, 0)}); err != nil {
		t.Fatal(err)
	}
	if len(cacheLeft(t, base)) != 2 {
		t.Fatalf("a zero FreeTarget trimmed the cache: %v", cacheLeft(t, base))
	}
}

// maybeGC carries the options into the policy it hands to the trim.
func TestMaybeGCAppliesItsPolicyOptions(t *testing.T) {
	base := t.TempDir()
	putEntry(t, base, "aa", "01-a", 8192, 3*time.Hour)
	maybeGC(base, nil, func(p *GCPolicy) { p.Free, p.FreeTarget = freeAs(t, base, 0), 1 })
	if len(cacheLeft(t, base)) != 0 {
		t.Fatalf("the option was dropped: %v", cacheLeft(t, base))
	}
	// A quiesce that refuses to run the trim (a run is live) removes nothing.
	putEntry(t, base, "aa", "02-a", 8192, 3*time.Hour)
	if err := os.Remove(filepath.Join(base, "gc.stamp")); err != nil {
		t.Fatal(err)
	}
	maybeGC(base, func(func() error) error { return nil },
		func(p *GCPolicy) { p.Free, p.FreeTarget = freeAs(t, base, 0), 1 })
	if len(cacheLeft(t, base)) != 1 {
		t.Fatalf("the cache was trimmed while the host was busy: %v", cacheLeft(t, base))
	}
}

func TestGCFreeBoundIsTwiceTheRequestsFloor(t *testing.T) {
	cfg := Config{Free: func(string) (uint64, error) { return 7, nil }}
	for _, c := range []struct {
		minFree, target int64
	}{
		{0, 2 * DefaultMinFree}, // the agent default
		{3 << 30, 6 << 30},
		{1 << 50, 2 * DefaultMinFree}, // one request must not set the target past the default
		{-1, 0},                       // the check is off, so is the bound
	} {
		var p GCPolicy
		gcFreeBound(cfg, &wire.Hello{MinFree: c.minFree})(&p)
		if p.FreeTarget != c.target {
			t.Errorf("MinFree %d: target %d, want %d", c.minFree, p.FreeTarget, c.target)
		}
		if c.target != 0 {
			if got, _ := p.Free("x"); got != 7 {
				t.Errorf("MinFree %d: the policy does not use the injected reader", c.minFree)
			}
		}
	}
}

// End to end: a host under the target frees its oldest build cache entries
// before the run, and the run then passes the floor it would have failed.
func TestServeTrimsTheBuildCacheBeforeTheFloorCheck(t *testing.T) {
	cfg := serveCfg(t, "")
	putEntry(t, cfg.Base, "aa", "01-a", 8192, 30*time.Hour)
	putEntry(t, cfg.Base, "bb", "02-a", 8192, 20*time.Hour)
	putEntry(t, cfg.Base, "cc", "03-a", 8192, 10*time.Hour)
	// Each entry removed frees 6 GiB over a 1 GiB start: the floor is 5 GiB, the
	// target 10 GiB, so two go (13 GiB free) and the newest stays.
	var removed uint64
	cfg.Free = func(base string) (uint64, error) {
		left := uint64(len(cacheLeft(t, base)))
		removed = 3 - left
		return 1<<30 + removed*(6<<30), nil
	}
	f := script("true")
	h := execHello(f)
	h.MinFree = 5 << 30
	r := serveLiveUpload(t, cfg, h, f)
	if code := r.exit(t).Code; code != 0 {
		t.Fatalf("the run was refused or failed: exit %d", code)
	}
	if got := strings.Join(cacheLeft(t, cfg.Base), " "); got != "cc/03-a" {
		t.Fatalf("left %q, want only the most recently used entry", got)
	}
}

func TestStatusShowsTheFreeSpaceOrSaysItIsUnknown(t *testing.T) {
	cfg := serveCfg(t, "")
	cfg.Free = func(string) (uint64, error) { return 3 << 30, nil }
	s := statusText(cfg)
	want := fmt.Sprintf("free %d bytes (3.0 GiB) under %s\n", uint64(3<<30), cfg.Base)
	if !strings.Contains(s, want) {
		t.Fatalf("status lacks %q:\n%s", want, s)
	}
	if strings.Index(s, "load1 ") > strings.Index(s, "free ") {
		t.Errorf("the free line must follow the load line:\n%s", s)
	}
	cfg.Free = func(string) (uint64, error) { return 0, errors.New("EIO boom") }
	s = statusText(cfg)
	if !strings.Contains(s, "free: unknown (") || !strings.Contains(s, "EIO boom") || strings.Contains(s, "free 0 bytes") {
		t.Fatalf("an unreadable filesystem must say so, never 0 bytes:\n%s", s)
	}
}

// A re-read of the free space that fails stops the trim: removing blind could
// empty the cache.
func TestPressureTrimStopsWhenAReReadOfFreeFails(t *testing.T) {
	base := t.TempDir()
	for i := 0; i < 5; i++ {
		putEntry(t, base, fmt.Sprintf("a%d", i), "e-a", 100, time.Duration(50-i)*time.Hour)
	}
	calls := 0
	free := func(string) (uint64, error) {
		calls++
		if calls > 1 {
			return 0, errors.New("EIO reread")
		}
		return 0, nil
	}
	err := trimGoCachePressure(base, free, 1<<40)
	if err == nil || !strings.Contains(err.Error(), "EIO reread") {
		t.Fatalf("err = %v, want the re-read error", err)
	}
	if n := len(cacheLeft(t, base)); n != 4 {
		t.Fatalf("%d entries left, want 4: one removal, then stop", n)
	}
}

// A cache subdirectory swapped for a link to an outside directory after the
// listing is not followed by the removals.
func TestPressureTrimDoesNotFollowADirectorySwappedAfterTheListing(t *testing.T) {
	out := t.TempDir()
	victim := filepath.Join(out, "01-a")
	if err := os.WriteFile(victim, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	base := t.TempDir()
	putEntry(t, base, "aa", "01-a", 100, 50*time.Hour)
	putEntry(t, base, "bb", "02-a", 100, 40*time.Hour)
	afterGoCacheList = func() {
		d := filepath.Join(base, "gocache", "aa")
		if err := os.RemoveAll(d); err != nil {
			t.Error(err)
		}
		if err := os.Symlink(out, d); err != nil {
			t.Error(err)
		}
	}
	defer func() { afterGoCacheList = nil }()
	err := trimGoCachePressure(base, func(string) (uint64, error) { return 0, nil }, 1<<40)
	if err == nil {
		t.Error("the swapped directory raised no error")
	}
	if b, rerr := os.ReadFile(victim); rerr != nil || string(b) != "keep" {
		t.Fatalf("a file outside the cache was removed through the swapped link: %q %v", b, rerr)
	}
	if _, serr := os.Lstat(filepath.Join(base, "gocache", "bb", "02-a")); serr == nil {
		t.Error("the other entries were not trimmed")
	}
}

// The listing is inside the time budget: a spent deadline lists nothing.
func TestListGoCacheStopsAtItsDeadline(t *testing.T) {
	base := t.TempDir()
	putEntry(t, base, "aa", "01-a", 100, time.Hour)
	r, err := os.OpenRoot(filepath.Join(base, "gocache"))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	es, cut := listGoCache(r, time.Now().Add(-time.Second))
	if !cut || len(es) != 0 {
		t.Fatalf("cut %v, %d entries: the listing ran past its deadline", cut, len(es))
	}
	es, cut = listGoCache(r, time.Now().Add(time.Hour))
	if cut || len(es) != 1 {
		t.Fatalf("cut %v, %d entries with time to spare", cut, len(es))
	}
}

// A directory swapped for a link to ANOTHER directory of the cache (which the
// root would follow) is refused all the same, and what it points at is kept.
func TestPressureTrimDoesNotFollowALinkInsideTheCache(t *testing.T) {
	base := t.TempDir()
	putEntry(t, base, "aa", "01-a", 100, 50*time.Hour)
	kept := putEntry(t, base, "zz", "01-a", 100, 60*time.Hour) // zz is no cache subdirectory
	afterGoCacheList = func() {
		d := filepath.Join(base, "gocache", "aa")
		if err := os.RemoveAll(d); err != nil {
			t.Error(err)
		}
		if err := os.Symlink("zz", d); err != nil {
			t.Error(err)
		}
	}
	defer func() { afterGoCacheList = nil }()
	if err := trimGoCachePressure(base, func(string) (uint64, error) { return 0, nil }, 1<<40); err == nil {
		t.Error("the swapped directory raised no error")
	}
	if _, err := os.Lstat(kept); err != nil {
		t.Fatalf("an entry reached through the swapped link was removed: %v", err)
	}
}

// A subdirectory that cannot be opened any more is an error, not a crash.
func TestPressureTrimReportsASubdirectoryThatCannotBeOpened(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("permission bits do not stop this user")
	}
	base := t.TempDir()
	putEntry(t, base, "aa", "01-a", 100, 50*time.Hour)
	d := filepath.Join(base, "gocache", "aa")
	afterGoCacheList = func() {
		if err := os.Chmod(d, 0); err != nil {
			t.Error(err)
		}
	}
	defer func() { afterGoCacheList = nil; _ = os.Chmod(d, 0o755) }()
	if err := trimGoCachePressure(base, func(string) (uint64, error) { return 0, nil }, 1<<40); err == nil {
		t.Error("an unopenable subdirectory raised no error")
	}
}

// A missing cache directory is an error, not a crash.
func TestPressureTrimReportsAMissingCache(t *testing.T) {
	base := t.TempDir()
	if err := trimGoCachePressure(base, func(string) (uint64, error) { return 0, nil }, 1<<40); err == nil {
		t.Error("a missing gocache raised no error")
	}
}

// goCacheEntries of a directory that is not there lists nothing.
func TestGoCacheEntriesOfAMissingDirectoryIsEmpty(t *testing.T) {
	if es := goCacheEntries(filepath.Join(t.TempDir(), "none")); len(es) != 0 {
		t.Fatalf("%d entries from a missing directory", len(es))
	}
}

// treeRemover removes a read-only file, ignores a missing name, and unlinks a
// symlink to a directory without following it: the directory it points to, and
// its mode, are untouched.
func TestTreeRemoverUnlinksAFileAndALinkAndIgnoresAMissingName(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("permission bits and symlinks")
	}
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "keep"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(outside, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(outside, 0o700) })
	if err := os.WriteFile(filepath.Join(dir, "f"), nil, 0o400); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "l")); err != nil {
		t.Fatal(err)
	}
	r, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	w := treeRemover{deadline: time.Now().Add(time.Hour)}
	for _, name := range []string{"f", "l", "missing"} {
		if err := w.remove(r, name); err != nil {
			t.Fatalf("remove(%s) = %v", name, err)
		}
	}
	for _, name := range []string{"f", "l"} {
		if _, err := os.Lstat(filepath.Join(dir, name)); err == nil {
			t.Errorf("%s was not removed", name)
		}
	}
	if fi, err := os.Stat(outside); err != nil || fi.Mode().Perm() != 0o500 {
		t.Errorf("the link target is %v, %v: the removal followed the link", fi, err)
	}
	if _, err := os.Stat(filepath.Join(outside, "keep")); err != nil {
		t.Errorf("the link target lost a file: %v", err)
	}
}
