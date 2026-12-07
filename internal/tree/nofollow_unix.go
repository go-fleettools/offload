//go:build !windows

package tree

import (
	"os"
	"syscall"
)

// noFollow makes open(2) refuse a final symlink component (O_NOFOLLOW) and
// never block on a FIFO swapped in after the check (O_NONBLOCK: a write-only
// open of a FIFO without a reader fails with ENXIO instead of waiting).
const noFollow = syscall.O_NOFOLLOW | syscall.O_NONBLOCK

// hardLinked reports a descriptor's file that has more than one link: writing
// it would change another path's content.
func hardLinked(fi os.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && st.Nlink > 1
}
