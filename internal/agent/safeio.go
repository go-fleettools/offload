package agent

import (
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
)

// The helpers below read and walk through openDir and openRead, so they go
// through safeOpen on every platform and the type-checked scan in
// TestOnlySafeOpenOpensPaths needs no exception for them.

// safeReadDir lists a directory like os.ReadDir (sorted by name), but opens it
// with openDir: a symlink, a FIFO or a file in its place is refused.
func safeReadDir(path string) ([]os.DirEntry, error) {
	f, err := openDir(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	ents, err := f.ReadDir(-1)
	sort.Slice(ents, func(i, j int) bool { return ents[i].Name() < ents[j].Name() })
	return ents, err
}

// safeWalk is filepath.WalkDir over safeReadDir: the root is lstat'd, never
// followed, and every directory is opened with openDir.
func safeWalk(root string, fn fs.WalkDirFunc) error {
	fi, err := os.Lstat(root)
	if err != nil {
		err = fn(root, nil, err)
	} else {
		err = walkEntry(root, fs.FileInfoToDirEntry(fi), fn)
	}
	if err == filepath.SkipDir || err == filepath.SkipAll {
		return nil
	}
	return err
}

func walkEntry(path string, d fs.DirEntry, fn fs.WalkDirFunc) error {
	if err := fn(path, d, nil); err != nil || !d.IsDir() {
		if err == filepath.SkipDir && d.IsDir() {
			err = nil
		}
		return err
	}
	ents, err := safeReadDir(path)
	if err != nil {
		if err = fn(path, d, err); err != nil {
			if err == filepath.SkipDir {
				err = nil
			}
			return err
		}
	}
	for _, e := range ents {
		if err := walkEntry(filepath.Join(path, e.Name()), e, fn); err != nil {
			if err == filepath.SkipDir {
				break
			}
			return err
		}
	}
	return nil
}

// readSmallFile reads a regular file (a /sys attribute) through openRead.
func readSmallFile(path string) ([]byte, error) {
	f, err := openRead(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(f)
}

// touchStamp makes the file's modification time now, creating it (0600) if it
// is missing. It goes through createLockFile: a FIFO or a symlink at the path
// is refused instead of blocking maybeGC (which holds gc.lock) or writing
// through the link. A failure only means the stamp is not renewed (the caller
// ignores it); it is returned so a test can tell a refusal from a write.
func touchStamp(path string) error {
	f, err := createLockFile(path)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.WriteAt([]byte{'\n'}, 0)
	return err
}
