//go:build !windows

package agent

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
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

// closeState closes the state directory and, if it exists, runs/ in it to every
// other user. MkdirAll gives 0700 only to what it creates: a directory left by
// another umask keeps its mode, and whoever can write to it can swap the agent,
// the caches or a run's files. What lies deeper keeps its own mode and is out of
// reach once the base is closed. The base may be a link, the user's own layout,
// so it is opened as "<base>/." and its target is closed; runs/ is only ever made
// by the agent, so a link there is refused.
func closeState(base string) error {
	if err := closeDir(base + dirSelf); err != nil {
		return fmt.Errorf("state directory: %w", err)
	}
	if err := closeDir(filepath.Join(base, "runs")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("run directory: %w", err)
	}
	return nil
}

// closeDir takes every permission on the directory at path away from group and
// others, and keeps its other bits. It opens the directory without following a
// link in the last component, and judges and changes it on that descriptor only.
func closeDir(path string) error {
	f, fi, err := safeOpenInfo(path, os.O_RDONLY, wantDir)
	if err != nil {
		return err
	}
	defer f.Close()
	if st, isStat := fi.Sys().(*syscall.Stat_t); !isStat || int(st.Uid) != geteuid() {
		return fmt.Errorf("%s is not owned by the user the agent runs as: its owner or root has to fix that", path)
	}
	if err := f.Chmod(fi.Mode() &^ 0o077); err != nil {
		return fmt.Errorf("%s cannot be closed to other users (%w): run chmod go-rwx %s", path, err, path)
	}
	return nil
}

// openDir opens a directory to list it, refusing anything else.
func openDir(path string) (*os.File, error) { return safeOpen(path, os.O_RDONLY, wantDir) }

// makeRemovable gives the directory at path (under base) mode 0700 BEFORE it is
// listed, so a directory the run left at 0000, 0100 or 0300 (no read permission)
// is reset like a 0555 one. The parent chain from base is resolved by
// openParentRoot, never through a symlink. A directory that can be opened is
// chmod'ed on its descriptor. One that cannot (no read permission) is chmod'ed
// through the os.Root of its parent, which the standard library implements with
// fchmodat(dirfd, name, mode, AT_SYMLINK_NOFOLLOW) on darwin and the BSDs, and on
// Linux with fchmodat2 or, on a kernel older than 6.6, an O_PATH|O_NOFOLLOW
// descriptor chmod'ed through /proc/self/fd (refused when /proc is not mounted:
// there is no by-name fallback, the directory then stays and counts against the
// cap). The name is never followed out of the parent: a link swapped in for it
// after the Lstat is never chmod'ed itself, and a target outside the parent is
// refused by the Root. What a swapped link can still reach is a sibling inside
// the same parent, in the tree being deleted.
func makeRemovable(base, path string) {
	parent, name, err := openParentRoot(base, path)
	if err != nil {
		return
	}
	defer parent.Close()
	if fi, err := parent.Lstat(name); err != nil || !fi.IsDir() {
		return
	}
	if f, err := openDirIn(parent, name); err == nil {
		_ = f.Chmod(0o700)
		f.Close()
		return
	}
	beforeChmod()
	_ = chmodInRoot(parent, name)
}

// openDirIn opens the directory name inside r and judges it on the descriptor:
// what fstat does not call a directory is closed and refused. It is openDir for a
// name already resolved through an os.Root. The Root never leads out of r: a
// symlink whose target lies outside is refused, but one whose target is inside r
// is followed (os.Root resolves links that stay in the root, O_NOFOLLOW or not),
// which is the sibling makeRemovable's comment allows for.
func openDirIn(r *os.Root, name string) (*os.File, error) {
	f, err := r.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY, 0)
	if err != nil {
		return nil, err
	}
	if fi, err := fstat(f); err != nil || !fi.IsDir() {
		f.Close()
		return nil, fmt.Errorf("%s: not a directory", name)
	}
	return f, nil
}

// openParentRoot resolves path, which must lie under base, one component at a
// time from base's parent: base's own name is a component like the others,
// because the tree being removed (a cache unit, a run directory) lies where the
// run can write, and a tree swapped for a link after it was listed must be
// refused like any directory inside it. Only base's parent is trusted. Every
// directory between it and path must be a real directory (a symlink there is
// refused, never followed), and each step is an os.Root, so a component swapped
// for a link after its check can still not lead out of the tree. Each step is
// opened as "<name>/.": os.Root then opens <name> as an intermediate component,
// with O_DIRECTORY, so a FIFO or a device swapped in after the Lstat fails with
// ENOTDIR instead of blocking the open (Root.OpenRoot opens its last component
// without O_DIRECTORY or O_NONBLOCK). It returns the Root of path's parent and
// path's own name.
func openParentRoot(base, path string) (*os.Root, string, error) {
	rel, err := filepath.Rel(base, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil, "", fmt.Errorf("%s is not under %s", path, base)
	}
	top := filepath.Base(base)
	if top == string(filepath.Separator) || top == "." || top == ".." {
		return nil, "", fmt.Errorf("%s has no parent to resolve it from", base)
	}
	parts := strings.Split(filepath.Join(top, rel), string(filepath.Separator))
	cur, err := os.OpenRoot(filepath.Dir(base) + dirSelf)
	if err != nil {
		return nil, "", err
	}
	for _, c := range parts[:len(parts)-1] {
		fi, err := cur.Lstat(c)
		if err != nil || !fi.IsDir() {
			cur.Close()
			return nil, "", fmt.Errorf("%s: %q is not a real directory", path, c)
		}
		afterLstat(cur, c)
		next, err := cur.OpenRoot(c + dirSelf)
		cur.Close()
		if err != nil {
			return nil, "", err
		}
		cur = next
	}
	return cur, parts[len(parts)-1], nil
}

// chmodInRoot and beforeChmod are variables so a test can observe that a
// directory openDir can open never takes the Root path, and swap the name
// between the check and the chmod.
// afterLstat runs between openParentRoot's check of a component and its open;
// a test swaps the component there.
var (
	chmodInRoot = func(r *os.Root, name string) error { return r.Chmod(name, 0o700) }
	beforeChmod = func() {}
	afterLstat  = func(*os.Root, string) {}
)

// dirSelf, appended to a name, makes every opener treat that name as a
// directory to walk through: the kernel (open) and os.Root (rootOpenDir, which
// passes O_DIRECTORY) both refuse anything else with ENOTDIR, before a FIFO's
// open could block.
const dirSelf = string(filepath.Separator) + "."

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
