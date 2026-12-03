//go:build !windows

package agent

import (
	"errors"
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

func flockNB(f *os.File) error {
	err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return errLockHeld
	}
	return err
}
