package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/go-fleettools/offload/internal/wire"
	"github.com/go-hamadryad/hamadryad/cobra"
)

// DelegatesFile is the allow-list of `offload test --delegate`, read from
// <os.UserConfigDir()>/offload/. One absolute path per line; blank lines and
// lines starting with # are ignored.
const DelegatesFile = "delegates"

// maxDelegatesBytes bounds the allow-list: it is read whole.
const maxDelegatesBytes = 64 << 10

// runDelegate runs the allow-listed program delegate on this machine in place
// of go test on the host, for code the host cannot run (another GOOS/GOARCH,
// an emulator, a board). The program is given rest as its arguments and the
// current directory; its status is read as go test's:
//
//	0   every test passed        -> 0
//	1   at least one failed      -> 1
//	any other status, a signal, a failure to start
//	    no verdict               -> wire.CodeNoVerdict
//
// so a sweep that reads offload's status never takes a runner's crash for a
// caught mutant.
func runDelegate(cmd *cobra.Command, d Deps, delegate string, rest []string) error {
	path, err := allowedDelegate(d, delegate)
	if err != nil {
		return err
	}
	dir, err := d.Getwd()
	if err != nil {
		return fail(wire.CodeUsage, "%v", err)
	}
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	c := exec.CommandContext(ctx, path, rest...)
	c.Dir = dir
	c.Env = append(os.Environ(), "OFFLOAD_DELEGATE="+path)
	c.Stdout, c.Stderr = cmd.OutOrStdout(), cmd.ErrOrStderr()
	runErr := c.Run()
	if runErr == nil {
		return nil
	}
	var ee *exec.ExitError
	if errors.As(runErr, &ee) && ee.ExitCode() == 1 {
		return &ExitError{Code: 1}
	}
	return fail(wire.CodeNoVerdict, "delegate %s gave no verdict: %v", path, runErr)
}

// allowedDelegate resolves delegate and returns its path when the allow-list
// names that same file. Every other case is a refusal (wire.CodeRefused): the
// delegate is code run on this machine, so it is named by the user, not by the
// command line that asks for it.
func allowedDelegate(d Deps, delegate string) (string, error) {
	if !filepath.IsAbs(delegate) {
		return "", fail(wire.CodeUsage, "--delegate wants an absolute path, got %q", delegate)
	}
	want, err := regularFile(delegate)
	if err != nil {
		return "", fail(wire.CodeRefused, "--delegate %s: %v", delegate, err)
	}
	list, err := readDelegates(d)
	if err != nil {
		return "", fail(wire.CodeRefused, "--delegate %s: %v", delegate, err)
	}
	for _, entry := range list {
		if r, err := regularFile(entry); err == nil && r == want {
			return want, nil
		}
	}
	return "", fail(wire.CodeRefused, "--delegate %s is not in the allow-list (%d entries); add its absolute path to %s",
		delegate, len(list), DelegatesFile)
}

// The file-system calls the delegate checks make, as seams: a test forces the
// failure that a real file system only gives in a race.
var (
	evalSymlinks = filepath.EvalSymlinks
	statPath     = os.Stat
	openFile     = func(name string) (*os.File, error) { return os.Open(name) }
	statOpen     = func(f *os.File) (os.FileInfo, error) { return f.Stat() }
)

// regularFile returns p with its symlinks resolved, when it is a regular file
// that others cannot rewrite.
func regularFile(p string) (string, error) {
	resolved, err := evalSymlinks(p)
	if err != nil {
		return "", err
	}
	fi, err := statPath(resolved)
	if err != nil {
		return "", err
	}
	if !fi.Mode().IsRegular() {
		return "", errors.New("not a regular file")
	}
	if err := notWritableByOthers(fi); err != nil {
		return "", err
	}
	return resolved, nil
}

// notWritableByOthers refuses a file that the group or the world can write:
// on Windows the mode bits say nothing, so it is not checked there.
func notWritableByOthers(fi os.FileInfo) error {
	if runtime.GOOS != "windows" && fi.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%v is writable by others", fi.Mode().Perm())
	}
	return nil
}

// readDelegates reads the allow-list. A missing file is an empty list.
func readDelegates(d Deps) ([]string, error) {
	cfg := d.ConfigDir
	if cfg == nil {
		cfg = os.UserConfigDir
	}
	base, err := cfg()
	if err != nil {
		return nil, fmt.Errorf("no config directory: %w", err)
	}
	name := filepath.Join(base, "offload", DelegatesFile)
	f, err := openFile(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := statOpen(f)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", name)
	}
	if err := notWritableByOthers(fi); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	var list []string
	sc := bufio.NewScanner(io.LimitReader(f, maxDelegatesBytes))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if !filepath.IsAbs(line) {
			return nil, fmt.Errorf("%s: %q is not an absolute path", name, line)
		}
		list = append(list, line)
	}
	return list, sc.Err()
}
