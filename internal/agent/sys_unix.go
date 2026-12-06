//go:build !windows

package agent

import (
	"errors"
	"math"
	"os"
	"syscall"
)

// errLockHeld is what flockNB returns when another process holds the lock.
var errLockHeld = errors.New("lock held")

func groupAttr() *syscall.SysProcAttr { return &syscall.SysProcAttr{Setpgid: true} }

func terminateGroup(pid int) error { return syscall.Kill(-pid, syscall.SIGTERM) }

func killGroup(pid int) error { return syscall.Kill(-pid, syscall.SIGKILL) }

// killedBy reports the signal that ended ps, if one did.
func killedBy(ps *os.ProcessState) (int, string, bool) {
	if ws, ok := ps.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return int(ws.Signal()), ws.Signal().String(), true
	}
	return 0, "", false
}

// openLockFile opens an existing lock file without following a symlink and
// without blocking on a FIFO or device planted in its place.
func openLockFile(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
}

// openDir opens a directory to list it, refusing anything else: a FIFO or a
// device swapped in for it after it was listed would block a plain open for
// ever (O_NONBLOCK and O_DIRECTORY make that open fail at once), and a symlink
// swapped in for the last path component is not followed. O_NOFOLLOW says
// nothing of the parents: a parent swapped for a symlink is followed.
func openDir(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_DIRECTORY, 0)
}

// notADir reports an openDir failure that means the entry is no longer the
// directory it was listed as (replaced by a file, a FIFO or a symlink).
func notADir(err error) bool {
	return errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.ELOOP)
}

func flockNB(f *os.File) error {
	err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return errLockHeld
	}
	return err
}

// fileID identifies a file on this machine (device and inode).
type fileID struct{ dev, ino uint64 }

// fileUsage returns the disk space fi occupies (allocated blocks, so a sparse
// file counts what it holds) and, for a file with several links, its identity
// so the caller counts it once.
func fileUsage(fi os.FileInfo) (bytes int64, id fileID, linked bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fi.Size(), fileID{}, false
	}
	blocks := int64(st.Blocks)
	if blocks > math.MaxInt64/512 {
		blocks = math.MaxInt64 / 512
	}
	return blocks * 512, fileID{uint64(st.Dev), uint64(st.Ino)}, st.Nlink > 1
}
