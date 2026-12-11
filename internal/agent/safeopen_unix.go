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
// type-checked scan of every package of the module (TestEveryPathFunctionIsNamed)
// refuses any reference, by any import alias or as a function value, to a
// function of os, syscall, io/fs, io/ioutil, path/filepath, os/exec and the
// other packages that take a path, unless a named table allows it with a
// reason; the opens are allowed in safeopen_*.go only. The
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

// getegid is os.Getegid: a locks directory that group can write is accepted only
// when that group is the caller's own (what a v0.2.1 install made under umask
// 002 leaves, with a private user group).
var getegid = os.Getegid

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

// CheckLocksDir judges the directory that holds the lock files, the one way the
// install script and the agent both do (a test runs the script and this function
// over the same shapes and requires the same verdict): a real directory (not a
// symlink or a file), owned by the caller, that others cannot write to and that
// group can write to only when the group is the caller's own (a v0.2.1 tree made
// under umask 002 is 0775 of the user's private group). Nothing else is asked,
// so a directory left at 0755, or one that carries a setgid bit or an inherited
// ACL, is accepted.
// The message never advises removing it: it holds the live core locks, and
// removing them lets two runs share a core.
func CheckLocksDir(path string) error {
	fi, err := os.Lstat(path)
	if err != nil {
		return err
	}
	st, isStat := fi.Sys().(*syscall.Stat_t)
	switch {
	case !fi.IsDir():
		return fmt.Errorf("%s is not a real directory (a symlink or a file): the lock files live there, so move it aside only while no offload run or install is live", path)
	case !isStat || int(st.Uid) != geteuid():
		return fmt.Errorf("%s is not owned by the user the agent runs as: the lock files live there, so do not remove it; have its owner or root fix the owner", path)
	case fi.Mode().Perm()&0o002 != 0, fi.Mode().Perm()&0o020 != 0 && int(st.Gid) != getegid():
		return fmt.Errorf("%s is writable by others, or by a group that is not yours (mode %04o): run chmod go-w on it, do not remove it, it holds the live lock files", path, fi.Mode().Perm())
	}
	return nil
}

// openLockFile opens an existing lock file: a regular file with one link.
func openLockFile(path string) (*os.File, error) { return safeOpen(path, os.O_RDWR, wantSole) }

// createLockFile opens a lock file, creating it (0600) if it is missing, under
// the same conditions as openLockFile.
func createLockFile(path string) (*os.File, error) { return safeOpen(path, os.O_RDWR, wantLockRW) }

// openDir opens a directory to list it, refusing anything else.
func openDir(path string) (*os.File, error) { return safeOpen(path, os.O_RDONLY, wantDir) }

// makeRemovable gives the directory at path mode 0700 BEFORE it is listed, so a
// directory the run left at 0000, 0100 or 0300 (no read permission: openDir
// cannot open it) is reset like a 0555 one. A directory openDir can open is
// chmod'ed on its descriptor. One it cannot is judged by Lstat: a symlink or
// anything but a directory is refused, then chmod'ed by name. The standard
// library has no fchmodat(AT_SYMLINK_NOFOLLOW) (and x/sys is on no import list),
// so a swap of that name for a link between the Lstat and the chmod is not closed;
// the run is the same user as the agent, so it gains nothing it cannot already do.
func makeRemovable(path string) {
	if f, err := openDir(path); err == nil {
		_ = f.Chmod(0o700)
		f.Close()
		return
	}
	if fi, err := os.Lstat(path); err == nil && fi.IsDir() {
		chmodByName(path)
	}
}

// chmodByName is the by-name fallback of makeRemovable, a variable so a test
// can observe that a directory openDir can open never takes it.
var chmodByName = func(path string) { _ = os.Chmod(path, 0o700) }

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
