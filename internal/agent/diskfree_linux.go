package agent

import "syscall"

// fragSize is f_frsize, the unit of f_bavail on linux.
func fragSize(st *syscall.Statfs_t) int64 { return int64(st.Frsize) }
