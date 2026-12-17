//go:build !windows

package agent

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Series-12 review (fable). A run owns GOMODCACHE (base/gomod) and GOCACHE
// (base/gocache): code under test can replace base/gomod/cache or base/gocache
// by a symlink to a directory outside the agent's base. The cache trim then
// lists THROUGH that parent (O_NOFOLLOW guards the last component only) and
// deletes what it finds outside the workspace. No race: the link is static.
func TestFableS12TrimDoesNotDeleteThroughASymlinkedModCache(t *testing.T) {
	base := t.TempDir()
	outside := t.TempDir()
	victim := filepath.Join(outside, "vcs", "victim", "precious")
	if err := os.MkdirAll(filepath.Dir(victim), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(victim, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	for _, p := range []string{victim, filepath.Dir(victim)} {
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(base, "gomod"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(base, "gomod", "cache")); err != nil {
		t.Fatal(err)
	}
	_ = trimCaches(base, time.Now(), GCPolicy{ModAge: time.Hour, FuzzAge: time.Hour})
	if _, err := os.Lstat(victim); err != nil {
		t.Errorf("the trim deleted a file OUTSIDE the agent base, through gomod/cache -> symlink: %v", err)
	}
}

func TestFableS12TrimDoesNotDeleteThroughASymlinkedGoCache(t *testing.T) {
	base := t.TempDir()
	outside := t.TempDir()
	victim := filepath.Join(outside, "fuzz", "pkg", "seed")
	if err := os.MkdirAll(filepath.Dir(victim), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(victim, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(victim, old, old); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(base, "gocache")); err != nil {
		t.Fatal(err)
	}
	_ = trimCaches(base, time.Now(), GCPolicy{ModAge: time.Hour, FuzzAge: time.Hour})
	if _, err := os.Lstat(victim); err != nil {
		t.Errorf("the trim deleted a file OUTSIDE the agent base, through gocache -> symlink: %v", err)
	}
}
