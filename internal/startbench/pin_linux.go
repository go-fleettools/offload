//go:build linux

package startbench

import (
	"syscall"
	"unsafe"
)

// setAffinity pins the calling thread (and so every child it forks) to cpu,
// sched_setaffinity(2) with pid 0. The caller keeps its goroutine locked to
// the thread.
func setAffinity(cpu int) error {
	m := affinityMask(cpu)
	if _, _, e := syscall.RawSyscall(syscall.SYS_SCHED_SETAFFINITY, 0, uintptr(len(m)*8), uintptr(unsafe.Pointer(&m[0]))); e != 0 {
		return e
	}
	return nil
}
