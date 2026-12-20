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

// FixUmask adds 022 to the umask of this process and of the jobs it starts, so
// what a run makes is never writable by group or others, whatever the host's
// umask is. It only tightens: a host at 077 stays at 077. It is process-wide: the
// agent command calls it, never Serve, which a client also runs in its own
// process.
func FixUmask() {
	old := syscall.Umask(0o077) // reading the umask sets it: the strict one meanwhile
	syscall.Umask(old | 0o022)
}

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
