package client

import (
	"testing"

	"github.com/go-fleettools/offload/internal/wire"
)

// allow must consult the Windows predicate: with the host forced to windows,
// a device name is refused and an ordinary name still passes.
func TestAllowRefusesWindowsNamesOnWindows(t *testing.T) {
	old := hostOS
	hostOS = "windows"
	t.Cleanup(func() { hostOS = old })
	// A fuzz corpus path: nothing but the Windows predicate refuses NUL.
	a := &artifactSink{h: &wire.Hello{Op: "fuzz"}}
	if a.allow("testdata/fuzz/FuzzX/NUL") {
		t.Error("allow(.../NUL) = true on windows")
	}
	if !a.allow("testdata/fuzz/FuzzX/seed") {
		t.Error("allow(.../seed) = false on windows")
	}
	hostOS = "linux"
	if !a.allow("testdata/fuzz/FuzzX/NUL") {
		t.Error("allow(.../NUL) = false on linux")
	}
}

// The client extracts result archives on Windows, where a device name, a
// trailing dot or space and a colon are not plain file names. Built on every
// platform: the function takes the GOOS it judges for.
func TestWindowsUnsafeNames(t *testing.T) {
	for _, p := range []string{"CON", "con.txt", "a/NUL", "a/nul.tar.gz", "COM1", "lpt9.x", "AUX.go",
		"CONIN$", "a./b", "a /b", "bin/prog.", "a:b", "x/a:stream", "PRN ",
		"COM¹", "com².txt", "a/COM³", "LPT¹", "lpt².x", "LPT³"} {
		if !windowsUnsafe(p, "windows") {
			t.Errorf("%q accepted on windows", p)
		}
		if windowsUnsafe(p, "linux") || windowsUnsafe(p, "darwin") {
			t.Errorf("%q refused off windows (those names are ordinary there)", p)
		}
	}
	for _, p := range []string{"bin/prog.exe", "COM", "COM10", "CONSOLE", "a/b.c", "NULL", "testdata/fuzz/FuzzX/seed", "LPT", "COM⁴", "COM¹¹"} {
		if windowsUnsafe(p, "windows") {
			t.Errorf("%q refused on windows", p)
		}
	}
}
