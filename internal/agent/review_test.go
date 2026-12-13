// Not built on windows: the agent is a stub there (sys_windows.go), and these
// tests drive the real agent with POSIX file modes, locks and shell scripts.

//go:build !windows

package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-fleettools/offload/internal/wire"
)

func TestLeaseReleaseNil(t *testing.T) {
	var l *lease
	l.release() // must not panic: a run that never acquired holds no lease
}

func TestStoreTouchRefreshesObject(t *testing.T) {
	s := store{t.TempDir()}
	data := []byte("abc")
	h := hashOf(data)
	if err := s.put(h, data); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(s.path(h), old, old); err != nil {
		t.Fatal(err)
	}
	s.touch(h)
	fi, err := os.Stat(s.path(h))
	if err != nil || time.Since(fi.ModTime()) > time.Hour {
		t.Fatalf("touch left the object old: %v %v", fi, err)
	}
}

func TestMaterializeRefusesDamagedObject(t *testing.T) {
	s := store{t.TempDir()}
	data := []byte("abc")
	h := hashOf(data)
	if err := s.put(h, data); err != nil {
		t.Fatal(err)
	}
	// Same size, other bytes: the size check alone would let it through.
	if err := os.WriteFile(s.path(h), []byte("abd"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := s.materialize([]wire.Entry{{Path: "a", Mode: 0o644, Size: 3, Hash: h}}, t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "damaged") {
		t.Fatalf("a damaged object must be refused: %v", err)
	}
	if s.has(h) {
		t.Error("a damaged object must be dropped so the next request uploads it again")
	}
}

func TestKeepFreshTouchesUntilStopped(t *testing.T) {
	dir := t.TempDir()
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(dir, old, old); err != nil {
		t.Fatal(err)
	}
	stop := keepFresh(dir, 10*time.Millisecond)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if fi, err := os.Stat(dir); err == nil && time.Since(fi.ModTime()) < time.Hour {
			stop()
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	stop()
	t.Fatal("the run directory was never refreshed")
}

func TestGCKeepsRefreshedRun(t *testing.T) {
	base := t.TempDir()
	run := filepath.Join(base, "runs", "live")
	if err := os.MkdirAll(run, 0o700); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(run, old, old); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := os.Chtimes(run, now, now); err != nil {
		t.Fatal(err)
	}
	if err := GC(base, time.Now(), DefaultGC); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(run); err != nil {
		t.Fatalf("GC removed a fresh run directory: %v", err)
	}
}
