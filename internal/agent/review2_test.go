// Not built on windows: the agent is a stub there (sys_windows.go), and these
// tests drive the real agent with POSIX file modes, locks and shell scripts.

//go:build !windows

package agent

import (
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"testing"
	"time"
)

// A run that leaves a read-only directory (a module cache made by `go` under
// TMPDIR) must still have its run directory removed at the end.
func TestServeRemovesARunDirectoryHoldingAReadOnlyDirectory(t *testing.T) {
	cfg := serveCfg(t, "true")
	f := script(`mkdir -p "$TMPDIR/m/sub" && echo x > "$TMPDIR/m/sub/go.mod" && chmod 0555 "$TMPDIR/m/sub"`)
	r := serveLiveUpload(t, cfg, execHello(f), f)
	if r.err != nil {
		t.Fatal(r.err)
	}
	runs := filepath.Join(cfg.Base, "runs")
	t.Cleanup(func() { _ = removeWritable(runs) })
	if got := names(t, runs); len(got) != 0 {
		t.Fatalf("run directory left: %v", got)
	}
}

// The garbage collector must remove an expired run holding a read-only directory.
func TestGCRemovesAnExpiredRunHoldingAReadOnlyDirectory(t *testing.T) {
	base := t.TempDir()
	run := filepath.Join(base, "runs", "old")
	sub := filepath.Join(run, "tmp", "m@v1.0.0")
	write(t, filepath.Join(sub, "go.mod"), []byte("x"), time.Now())
	if err := os.Chmod(sub, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = removeWritable(run) })
	past := time.Now().Add(-30 * 24 * time.Hour)
	if err := os.Chtimes(run, past, past); err != nil {
		t.Fatal(err)
	}
	if err := GC(base, time.Now(), DefaultGC); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(run); err == nil {
		t.Error("expired run directory with a read-only subdirectory kept")
	}
}

// Each cache/vcs/<hash> is one unit: never single files of a git repository.
func TestModUnitsTakeAVCSRepositoryWhole(t *testing.T) {
	root := t.TempDir()
	at := time.Now()
	write(t, filepath.Join(root, "cache/vcs/h1/objects/pack/a.pack"), []byte("12345"), at)
	write(t, filepath.Join(root, "cache/vcs/h1/HEAD"), []byte("ref"), at.Add(-time.Hour))
	write(t, filepath.Join(root, "cache/vcs/h1.lock"), nil, at)
	write(t, filepath.Join(root, "cache/vcs/h1.info"), []byte("i"), at)
	write(t, filepath.Join(root, "cache/download/m/@v/v1.zip"), []byte("z"), at)
	var got []string
	var h1 cacheUnit
	for _, u := range modUnits(root) {
		rel, _ := filepath.Rel(root, u.path)
		got = append(got, rel)
		if rel == "cache/vcs/h1" {
			h1 = u
		}
	}
	sort.Strings(got)
	want := []string{"cache/download/m/@v/v1.zip", "cache/vcs/h1"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("units = %v, want %v", got, want)
	}
	if h1.size <= 0 || h1.mod.Before(at.Add(-time.Minute)) {
		t.Errorf("repository unit size %d mod %v", h1.size, h1.mod)
	}
}

// An old repository goes whole, not file by file.
func TestTrimRemovesAnOldVCSRepositoryWhole(t *testing.T) {
	base := t.TempDir()
	old := time.Now().Add(-100 * 24 * time.Hour)
	repo := filepath.Join(base, "gomod/cache/vcs/h1")
	write(t, filepath.Join(repo, "objects/o"), []byte("1"), old)
	write(t, filepath.Join(repo, "HEAD"), []byte("2"), time.Now()) // newest file keeps the unit young
	if err := trimCaches(base, time.Now(), GCPolicy{ModAge: 60 * 24 * time.Hour}); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"objects/o", "HEAD"} {
		if _, err := os.Stat(filepath.Join(repo, p)); err != nil {
			t.Errorf("%s was cut out of a repository that is still young: %v", p, err)
		}
	}
	if err := trimCaches(base, time.Now().Add(120*24*time.Hour), GCPolicy{ModAge: 60 * 24 * time.Hour}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(repo); err == nil {
		t.Error("expired repository kept")
	}
}

// GC bounds the size of runs/ by evicting the oldest finished run directories,
// and never one touched recently enough to be a live run.
func TestGCBoundsTheSizeOfRunsAndSparesALiveRun(t *testing.T) {
	base := t.TempDir()
	now := time.Now()
	u := diskBlock(t) // sizes below are in disk blocks (treeSize counts blocks)
	mk := func(name string, age time.Duration, blocks int) string {
		dir := filepath.Join(base, "runs", name)
		write(t, filepath.Join(dir, "tmp", "blob"), incompressible(t, blocks*u), now.Add(-age))
		if err := os.Chtimes(dir, now.Add(-age), now.Add(-age)); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	oldest := mk("oldest", 5*time.Hour, 4)
	older := mk("older", 4*time.Hour, 4)
	newer := mk("newer", 3*time.Hour, 4)
	live := mk("live", time.Minute, 40) // alone above the cap, but live
	t.Cleanup(func() { _ = removeWritable(filepath.Join(base, "runs")) })
	for _, dir := range []string{oldest, older, newer} {
		settledSize(t, dir, 4*u)
	}
	settledSize(t, live, 40*u)

	p := DefaultGC
	p.RunMax = int64(10 * u)
	if err := GC(base, now, p); err != nil {
		t.Fatal(err)
	}
	exists := func(p string) bool { _, err := os.Stat(p); return err == nil }
	if !exists(live) {
		t.Error("a live run directory was evicted")
	}
	if exists(oldest) || exists(older) || exists(newer) {
		t.Errorf("finished runs kept over the cap: oldest=%v older=%v newer=%v", exists(oldest), exists(older), exists(newer))
	}

	// Within the cap nothing goes, and a zero cap disables the bound.
	a := mk("a", 5*time.Hour, 3)
	b := mk("b", 4*time.Hour, 3)
	sizeA, sizeB := settledSize(t, a, 3*u), settledSize(t, b, 3*u)
	p.RunMax = int64(100 * u)
	if err := GC(base, now, p); err != nil || !exists(a) || !exists(b) {
		t.Errorf("runs under the cap were evicted: %v", err)
	}
	p.RunMax = 0
	if err := GC(base, now, p); err != nil || !exists(a) || !exists(b) {
		t.Errorf("a zero cap evicted runs: %v", err)
	}

	// The oldest go first: room for one of the two leaves the newer.
	if err := removeWritable(live); err != nil {
		t.Fatal(err)
	}
	p.RunMax = sizeB + sizeA/2
	if err := GC(base, now, p); err != nil {
		t.Fatal(err)
	}
	if exists(a) || !exists(b) {
		t.Errorf("eviction order wrong: a=%v b=%v", exists(a), exists(b))
	}
}
