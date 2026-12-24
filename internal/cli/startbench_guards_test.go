package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/go-fleettools/offload/internal/client"
	"github.com/go-fleettools/offload/internal/wire"
)

// safely runs fn and turns a panic into an error that is no usage refusal, so
// a guard whose removal crashes the code after it fails an assertion instead
// of killing the test binary (a crash is luck, not a test of the guard).
func safely(fn func() error) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("panic: %v", p)
		}
	}()
	return fn()
}

// launcherSafe is writeLauncher with a panic turned into an error.
func launcherSafe(p string) (name string, rm func(), err error) {
	defer func() {
		if r := recover(); r != nil {
			name, rm, err = "", nil, fmt.Errorf("panic: %v", r)
		}
	}()
	return writeLauncher(p)
}

// Every refusal says what it refused: a later check would also exit with a
// usage code, so the code alone cannot tell the guards apart.
func TestStartbenchRefusalMessages(t *testing.T) {
	noELF(t)
	d := t.TempDir()
	a := sbScript(t, d, "a", "echo a\n")
	if err := os.Mkdir(filepath.Join(d, "adir"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		args []string
		want string
	}{
		"bad aa":        {[]string{"--aa", "x", "x=" + a, "y=" + a}, `--aa "x": want two different labels`},
		"file missing":  {[]string{"--file", "nope", "x=" + a, "y=" + a}, "--file nope: not a readable regular file"},
		"file is a dir": {[]string{"--file", "adir", "x=" + a, "y=" + a}, "--file adir: not a readable regular file"},
		"stdin missing": {[]string{"--stdin", "nope", "x=" + a, "y=" + a}, "--stdin nope: not a readable regular file"},
		"stdin is dir":  {[]string{"--stdin", "adir", "x=" + a, "y=" + a}, "--stdin adir: not a readable regular file"},
	} {
		_, _, err := runSB(t, d, &scripted{}, c.args...)
		if exitCode(err) != wire.CodeUsage || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestStartbenchGetwdFails(t *testing.T) {
	noELF(t)
	d := t.TempDir()
	a := sbScript(t, d, "a", "echo a\n")
	root := NewRoot(Deps{
		Transport: func(*Options) (client.Transport, error) { return &scripted{}, nil },
		Getwd:     func() (string, error) { return "", errors.New("gone") },
		Getenv:    onHost, Version: "v0.0.0", DriverPath: "/stub/driver",
	})
	root.SetOut(&bytes.Buffer{})
	root.SetErr(&bytes.Buffer{})
	root.SetArgs([]string{"startbench", "x=" + a, "y=" + a})
	if err := safely(func() error { return root.ExecuteContext(context.Background()) }); exitCode(err) != wire.CodeUsage || !strings.Contains(err.Error(), "gone") {
		t.Fatalf("%v", err)
	}
}

func TestStartbenchLauncherFails(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("cache directory rules differ")
	}
	t.Setenv("HOME", "")
	t.Setenv("XDG_CACHE_HOME", "")
	d := t.TempDir()
	a := sbScript(t, d, "a", "echo a\n")
	noELF(t)
	tr := &scripted{}
	_, _, err := runSB(t, d, tr, "x="+a, "y="+a)
	if exitCode(err) != wire.CodeUsage || !strings.Contains(err.Error(), "HOME") || tr.started != 0 {
		t.Fatalf("%v (connections %d)", err, tr.started)
	}
}

func TestStartbenchTransportAndDriverFail(t *testing.T) {
	noELF(t)
	d := t.TempDir()
	a := sbScript(t, d, "a", "echo a\n")
	run := func(deps Deps) error {
		deps.Getwd, deps.Getenv, deps.Version = func() (string, error) { return d, nil }, onHost, "v0.0.0"
		root := NewRoot(deps)
		root.SetOut(&bytes.Buffer{})
		root.SetErr(&bytes.Buffer{})
		root.SetArgs([]string{"startbench", "x=" + a, "y=" + a})
		return safely(func() error { return root.ExecuteContext(context.Background()) })
	}
	boom := errors.New("no transport")
	if err := run(Deps{Transport: func(*Options) (client.Transport, error) { return nil, boom }}); !errors.Is(err, boom) {
		t.Errorf("transport: %v", err)
	}
	tr := &scripted{}
	err := run(Deps{Transport: func(*Options) (client.Transport, error) { return tr, nil }})
	if exitCode(err) != wire.CodeUsage || !strings.Contains(err.Error(), "needs the ssh transport") || tr.started != 0 {
		t.Errorf("driver: %v (connections %d)", err, tr.started)
	}
}

func TestStartbenchRunCommandRefusals(t *testing.T) {
	bin := t.TempDir()
	root := host(t, "0.10 0 0 1/1 1\n")
	notDir := filepath.Join(bin, "plain")
	if err := os.WriteFile(notDir, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		args []string
		want string
	}{
		"bad aa":          {[]string{"--bin-dir", bin, "--aa", "p", "p=a", "q=a"}, `--aa "p": want two different labels`},
		"bad spec":        {[]string{"--bin-dir", bin, "--aa", "p,q", "p", "q=a"}, "p"},
		"files is no dir": {[]string{"--bin-dir", notDir, "--aa", "p,q", "p=a", "q=a"}, "not a directory"},
	} {
		_, _, err := runDriver(t, append([]string{"--root", root}, c.args...)...)
		if exitCode(err) != wire.CodeUsage || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestWriteLauncherFailures(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("cache directory rules differ")
	}
	t.Run("no cache dir", func(t *testing.T) {
		t.Setenv("HOME", "")
		t.Setenv("XDG_CACHE_HOME", "")
		if _, _, err := launcherSafe("/x"); err == nil {
			t.Fatal("no cache directory, no launcher")
		}
	})
	t.Run("cache dir under a file", func(t *testing.T) {
		f := filepath.Join(t.TempDir(), "plain")
		os.WriteFile(f, []byte("x"), 0o644)
		t.Setenv("HOME", f)
		t.Setenv("XDG_CACHE_HOME", f)
		if _, _, err := launcherSafe("/x"); err == nil || !strings.Contains(err.Error(), "mkdir") {
			t.Fatalf("a directory cannot be made under a file: %v", err)
		}
	})
	t.Run("read-only cache dir", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root writes anywhere")
		}
		t.Setenv("HOME", t.TempDir())
		t.Setenv("XDG_CACHE_HOME", t.TempDir())
		c, err := os.UserCacheDir()
		if err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(c, "offload")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, 0o500); err != nil {
			t.Fatal(err)
		}
		defer os.Chmod(dir, 0o755)
		if _, _, err := launcherSafe("/x"); err == nil {
			t.Fatal("no temporary file in a read-only directory")
		}
	})
	t.Run("temp file cannot be created", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		t.Setenv("XDG_CACHE_HOME", t.TempDir())
		boom := errors.New("no inode")
		old := launcherTemp
		launcherTemp = func(string, string) (*os.File, error) { return nil, boom }
		defer func() { launcherTemp = old }()
		if name, rm, err := launcherSafe("/x"); !errors.Is(err, boom) || name != "" || rm != nil {
			t.Fatalf("%q %v", name, err)
		}
	})
	t.Run("launcher is runnable", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		t.Setenv("XDG_CACHE_HOME", t.TempDir())
		name, rm, err := launcherSafe("/x")
		if err != nil {
			t.Fatal(err)
		}
		defer rm()
		st, err := os.Stat(name)
		if err != nil || st.Mode().Perm() != 0o700 {
			t.Fatalf("%v %v", st, err)
		}
	})
	t.Run("chmod fails", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		t.Setenv("XDG_CACHE_HOME", t.TempDir())
		old := launcherOut
		// The file vanishes after it was opened: the write and the close
		// succeed, the chmod by name cannot.
		launcherOut = func(f *os.File) io.Writer { os.Remove(f.Name()); return f }
		defer func() { launcherOut = old }()
		name, rm, err := launcherSafe("/x")
		if err == nil || !errors.Is(err, os.ErrNotExist) || name != "" || rm != nil {
			t.Fatalf("%q %v", name, err)
		}
	})
	t.Run("write fails", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		t.Setenv("XDG_CACHE_HOME", t.TempDir())
		boom := errors.New("disk full")
		old := launcherOut
		launcherOut = func(*os.File) io.Writer { return badWriter{werr: boom} }
		defer func() { launcherOut = old }()
		if _, _, err := launcherSafe("/x"); !errors.Is(err, boom) {
			t.Fatalf("%v", err)
		}
		c, _ := os.UserCacheDir()
		if left, _ := filepath.Glob(filepath.Join(c, "offload", "startbench-*.sh")); len(left) != 0 {
			t.Fatalf("a failed launcher stayed behind: %v", left)
		}
	})
}

type badWriter struct{ werr, cerr error }

func (b badWriter) Write(p []byte) (int, error) {
	if b.werr != nil {
		return 0, b.werr
	}
	return len(p), nil
}
