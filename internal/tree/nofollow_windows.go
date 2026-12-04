//go:build windows

package tree

// noFollow is zero on Windows: SafeCreate's Lstat checks refuse a symlink
// there, and the agent that extracts trees runs only on Linux.
const noFollow = 0
