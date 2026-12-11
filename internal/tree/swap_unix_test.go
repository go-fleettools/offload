//go:build !windows

package tree

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// A path swapped in between SafeCreate's last check and its open (the window of a
// process with the same uid) is refused, never blocked on and never written to.
func TestSafeCreateRefusesWhatIsSwappedInBeforeTheOpen(t *testing.T) {
	cases := []struct {
		name string
		swap func(t *testing.T, full, victim string) (undo func())
	}{
		{"FIFO nobody reads", func(t *testing.T, full, victim string) func() {
			if err := syscall.Mkfifo(full, 0o600); err != nil {
				t.Skip(err)
			}
			return func() {}
		}},
		// a reader makes the open of the FIFO succeed: only the judgement on the
		// descriptor can refuse it
		{"FIFO with a reader", func(t *testing.T, full, victim string) func() {
			if err := syscall.Mkfifo(full, 0o600); err != nil {
				t.Skip(err)
			}
			r, err := os.OpenFile(full, os.O_RDONLY|syscall.O_NONBLOCK, 0)
			if err != nil {
				t.Fatal(err)
			}
			return func() { r.Close() }
		}},
		// a hard link passes the regular-file test: only the link count refuses it,
		// and the truncation must come after that judgement (the victim keeps "keep")
		{"hard link to a file", func(t *testing.T, full, victim string) func() {
			if err := os.Link(victim, full); err != nil {
				t.Skip(err)
			}
			return func() {}
		}},
		{"symlink to a file", func(t *testing.T, full, victim string) func() {
			if err := os.Symlink(victim, full); err != nil {
				t.Skip(err)
			}
			return func() {}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dest := t.TempDir()
			victim := filepath.Join(t.TempDir(), "victim")
			if err := os.WriteFile(victim, []byte("keep"), 0o644); err != nil {
				t.Fatal(err)
			}
			var undo func()
			beforeOpen = func(full string) { undo = c.swap(t, full, victim) }
			t.Cleanup(func() {
				beforeOpen = func(string) {}
				if undo != nil {
					undo()
				}
			})
			done := make(chan error, 1)
			go func() {
				f, err := SafeCreate(dest, "x", 0o644)
				if f != nil {
					f.Close()
				}
				done <- err
			}()
			select {
			case err := <-done:
				if err == nil {
					t.Error("a swapped-in path was created through")
				}
			case <-time.After(10 * time.Second):
				t.Fatal("SafeCreate blocked on the swapped-in path")
			}
			if b, _ := os.ReadFile(victim); string(b) != "keep" {
				t.Errorf("the victim was written: %q", b)
			}
		})
	}
}
