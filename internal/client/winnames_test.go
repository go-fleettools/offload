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
	a := &artifactSink{h: &wire.Hello{Op: "build"}}
	if a.allow("bin/NUL") {
		t.Error("allow(bin/NUL) = true on windows")
	}
	if !a.allow("prog.exe") {
		t.Error("allow(prog.exe) = false on windows")
	}
}

// The client extracts result archives on Windows, where a device name, a
// trailing dot or space and a colon are not plain file names. Built on every
// platform: the function takes the GOOS it judges for.
func TestWindowsUnsafeNames(t *testing.T) {
	for _, p := range []string{"CON", "con.txt", "a/NUL", "a/nul.tar.gz", "COM1", "lpt9.x", "AUX.go",
		"CONIN$", "a./b", "a /b", "bin/prog.", "a:b", "x/a:stream", "PRN "} {
		if !windowsUnsafe(p, "windows") {
			t.Errorf("%q accepted on windows", p)
		}
		if windowsUnsafe(p, "linux") || windowsUnsafe(p, "darwin") {
			t.Errorf("%q refused off windows (those names are ordinary there)", p)
		}
	}
	for _, p := range []string{"bin/prog.exe", "COM", "COM10", "CONSOLE", "a/b.c", "NULL", "testdata/fuzz/FuzzX/seed", "LPT"} {
		if windowsUnsafe(p, "windows") {
			t.Errorf("%q refused on windows", p)
		}
	}
}
