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
	if h1.size != 8 || h1.mod.Before(at.Add(-time.Minute)) {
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
