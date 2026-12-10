package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/go-fleettools/offload/internal/client"
	"github.com/go-fleettools/offload/internal/wire"
)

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
		Getenv:    noenv, Version: "v0.0.0", DriverPath: "/stub/driver",
	})
	root.SetOut(&bytes.Buffer{})
	root.SetErr(&bytes.Buffer{})
	root.SetArgs([]string{"startbench", "x=" + a, "y=" + a})
	if err := root.ExecuteContext(context.Background()); exitCode(err) != wire.CodeUsage || !strings.Contains(err.Error(), "gone") {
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
		deps.Getwd, deps.Getenv, deps.Version = func() (string, error) { return d, nil }, noenv, "v0.0.0"
		root := NewRoot(deps)
		root.SetOut(&bytes.Buffer{})
		root.SetErr(&bytes.Buffer{})
		root.SetArgs([]string{"startbench", "x=" + a, "y=" + a})
		return root.ExecuteContext(context.Background())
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
		if _, _, err := writeLauncher("/x"); err == nil {
			t.Fatal("no cache directory, no launcher")
		}
	})
	t.Run("cache dir under a file", func(t *testing.T) {
		f := filepath.Join(t.TempDir(), "plain")
		os.WriteFile(f, []byte("x"), 0o644)
		t.Setenv("HOME", f)
		t.Setenv("XDG_CACHE_HOME", f)
		if _, _, err := writeLauncher("/x"); err == nil || !strings.Contains(err.Error(), "mkdir") {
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
		if _, _, err := writeLauncher("/x"); err == nil {
			t.Fatal("no temporary file in a read-only directory")
		}
	})
	t.Run("write fails", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		t.Setenv("XDG_CACHE_HOME", t.TempDir())
		boom := errors.New("disk full")
		old := launcherWrite
		launcherWrite = func(w io.WriteCloser, _ string) error { w.Close(); return boom }
		defer func() { launcherWrite = old }()
		if _, _, err := writeLauncher("/x"); !errors.Is(err, boom) {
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
func (b badWriter) Close() error { return b.cerr }

func TestWriteScriptErrors(t *testing.T) {
	werr, cerr := errors.New("write"), errors.New("close")
	if err := writeScript(badWriter{}, "/x"); err != nil {
		t.Errorf("clean: %v", err)
	}
	if err := writeScript(badWriter{werr: werr}, "/x"); !errors.Is(err, werr) {
		t.Errorf("write: %v", err)
	}
	if err := writeScript(badWriter{cerr: cerr}, "/x"); !errors.Is(err, cerr) {
		t.Errorf("close: %v", err)
	}
	if err := writeScript(badWriter{werr: werr, cerr: cerr}, "/x"); !errors.Is(err, werr) {
		t.Errorf("both: %v", err)
	}
}
