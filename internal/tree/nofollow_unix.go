//go:build !windows

package tree

import "syscall"

// noFollow makes open(2) refuse a final symlink component.
const noFollow = syscall.O_NOFOLLOW
