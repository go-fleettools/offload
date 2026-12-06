//go:build !windows

package agent

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// what safeOpen requires of the file it opened.
type want int

const (
	wantFile   want = iota // a regular file
	wantSole               // a regular file with link count 1
	wantDir                // a directory
	wantLockRW             // wantSole, created if missing
)

// errNotSafe is what safeOpen returns for a file of the wrong kind.
var errNotSafe = errors.New("not a plain file of the expected kind")

// safeOpen is the only way the agent opens a path it did not create itself. A
// type-checked scan (TestOnlySafeOpenOpensPaths) refuses every reference, by
// any import alias or as a function value, to the open, read-file, read-dir and
// walk functions of os, io/fs, path/filepath, io/ioutil, syscall and x/sys/unix
// outside safeopen_*.go; stat, rename, remove, mkdir and chmod are not covered.
// The
// last path component is never followed (O_NOFOLLOW: a symlink fails with ELOOP,
// a dangling one too, even when creating), the open never blocks on a FIFO or a
// device (O_NONBLOCK), and every judgement is made on the descriptor (fstat), so
// nothing can be swapped in between a check and the use. O_NOFOLLOW says nothing
// of the parent components: a parent swapped for a symlink is followed.
func safeOpen(path string, flag int, w want) (*os.File, error) {
	f, _, err := safeOpenInfo(path, flag, w)
	return f, err
}

// fstat is f.Stat; a test substitutes one that fails.
var fstat = func(f *os.File) (os.FileInfo, error) { return f.Stat() }

// geteuid is os.Geteuid; a test substitutes another user. A lock file (wantSole,
// wantLockRW) must be owned by it: the install script replaces nothing it does
// not own, and the agent never locks a file another user planted.
var geteuid = os.Geteuid

// safeOpenInfo is safeOpen that also returns the descriptor's FileInfo, so a
// caller never stats the path again.
func safeOpenInfo(path string, flag int, w want) (*os.File, os.FileInfo, error) {
	flag |= syscall.O_NOFOLLOW | syscall.O_NONBLOCK
	switch w {
	case wantDir:
		flag |= syscall.O_DIRECTORY
	case wantLockRW:
		flag |= os.O_CREATE
	}
	f, err := os.OpenFile(path, flag, 0o600)
	if err != nil {
		return nil, nil, err
	}
	fi, err := fstat(f)
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	ok := fi.Mode().IsRegular()
	if w == wantDir {
		ok = fi.IsDir()
	}
	if ok && (w == wantSole || w == wantLockRW) {
		_, _, linked := fileUsage(fi)
		st, isStat := fi.Sys().(*syscall.Stat_t)
		ok = !linked && isStat && int(st.Uid) == geteuid()
	}
	if !ok {
		f.Close()
		return nil, nil, fmt.Errorf("%s: %w", path, errNotSafe)
	}
	return f, fi, nil
}

// openLockFile opens an existing lock file: a regular file with one link.
func openLockFile(path string) (*os.File, error) { return safeOpen(path, os.O_RDWR, wantSole) }

// createLockFile opens a lock file, creating it (0600) if it is missing, under
// the same conditions as openLockFile.
func createLockFile(path string) (*os.File, error) { return safeOpen(path, os.O_RDWR, wantLockRW) }

// openDir opens a directory to list it, refusing anything else.
func openDir(path string) (*os.File, error) { return safeOpen(path, os.O_RDONLY, wantDir) }

// openRead opens a regular file to read it.
func openRead(path string) (*os.File, error) { return safeOpen(path, os.O_RDONLY, wantFile) }

// openReadInfo is openRead that also returns the descriptor's FileInfo.
func openReadInfo(path string) (*os.File, os.FileInfo, error) {
	return safeOpenInfo(path, os.O_RDONLY, wantFile)
}

// notADir reports an openDir failure that means the entry is no longer the
// directory it was listed as (replaced by a file, a FIFO or a symlink).
func notADir(err error) bool {
	return errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.ELOOP) || errors.Is(err, errNotSafe)
}
