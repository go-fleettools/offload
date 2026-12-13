//go:build linux

package startbench

import (
	"os"
	"syscall"
)

// usageOf reads the child's resource usage from the wait4 result
// (os.ProcessState.SysUsage). ok is false when the kernel gave none.
func usageOf(ps *os.ProcessState) (Usage, bool) {
	if ps == nil {
		return Usage{}, false
	}
	ru, ok := ps.SysUsage().(*syscall.Rusage)
	if !ok || ru == nil {
		return Usage{}, false
	}
	return Usage{
		Minflt: float64(ru.Minflt), Majflt: float64(ru.Majflt),
		MaxRSS: float64(ru.Maxrss), // KiB on Linux
		Nvcsw:  float64(ru.Nvcsw), Nivcsw: float64(ru.Nivcsw),
	}, true
}
