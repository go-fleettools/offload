//go:build windows

package tree

import "os"

// noFollow is zero on Windows: SafeCreate's Lstat checks refuse a symlink
// there. The client extracts result archives on Windows too (artifacts.go), so
// that Lstat check is the only symlink defence on that platform.
const noFollow = 0

// hardLinked is false on Windows: the link count is not read there, so a hard
// link made inside the extraction directory by another local process is not
// refused on that platform.
func hardLinked(os.FileInfo) bool { return false }
