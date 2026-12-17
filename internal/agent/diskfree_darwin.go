package agent

import "syscall"

// fragSize: darwin's statfs has no f_frsize; f_bavail counts f_bsize units.
func fragSize(*syscall.Statfs_t) int64 { return 0 }
