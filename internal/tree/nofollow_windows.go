//go:build windows

package tree

import "os"

// noFollow is zero on Windows: SafeCreate's Lstat checks refuse a symlink
// there, and the agent that extracts trees runs only on Linux.
const noFollow = 0

// hardLinked is false on Windows: the agent that extracts trees runs on Linux.
func hardLinked(os.FileInfo) bool { return false }
