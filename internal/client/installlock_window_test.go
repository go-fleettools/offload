// Linux only: the install script runs on the Linux remote and takes its lock
// through /dev/fd/N, which resolves to the open file on Linux, not on macOS.

//go:build linux

package client

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// The `<>` open creates a missing lock file, and between the script's check of
// the path and that open a same-uid process can swap in a dangling link. The
// open then creates the link's target, wherever it is. The script must refuse
// (the post-open check on /dev/fd/9), and the file it created is the whole of
// the damage: empty, regular, owned by the caller. Only the caller's own uid can
// swap the link (the locks directory is checked to be theirs and not writable by
// others), so the window is same-uid-only.
func TestDanglingLinkSwappedInBeforeTheOpenIsRefusedAndBounded(t *testing.T) {
	requireDevFd(t)
	realFind, err := exec.LookPath("find")
	if err != nil {
		t.Skip(err)
	}
	outside := t.TempDir() // not under the locks directory
	landed := filepath.Join(outside, "landed")
	e := newEnv(t, map[string]string{
		"find": swapAfterCheck(realFind, `rm -f "$f"; ln -s `+landed+` "$f"`),
	})
	se, err := e.run("")
	if err == nil {
		t.Fatalf("the install went on over a swapped lock file: %s", se)
	}
	if !strings.Contains(se, "swapped after the check") {
		t.Errorf("refused for another reason: %s", se)
	}
	fi, err := os.Lstat(landed)
	if err != nil {
		t.Fatalf("the empty file did not land at the link's target: %v", err)
	}
	// The creating open is the one after the check, under the caller's own umask
	// (the umask-077 open is the first, before the check), so the mode is not
	// asserted beyond "no execute bit"; what bounds the window is the owner.
	if fi.Size() != 0 || fi.Mode()&os.ModeType != 0 || fi.Mode().Perm()&0o111 != 0 {
		t.Errorf("the file the open created is %v size %d, want an empty regular non-executable file", fi.Mode(), fi.Size())
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != os.Getuid() {
		t.Errorf("the created file is not owned by the caller: %v", fi.Sys())
	}
	if ents, err := os.ReadDir(outside); err != nil || len(ents) != 1 {
		t.Errorf("more than the one file landed outside: %v %v", ents, err)
	}
}
