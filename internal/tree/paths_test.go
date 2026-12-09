// Path and manifest refusals. These tests assert nothing about POSIX
// permission bits, so they are built on every platform: the client extracts
// result archives on Windows, where a backslash is a path separator.

package tree

import (
	"errors"
	"strings"
	"testing"

	"github.com/go-fleettools/offload/internal/wire"
)

func TestCleanRel(t *testing.T) {
	good := []string{"a", "a/b", "pkg/testdata/x.golden", ".hidden/f", "a b/c", "é/ü"}
	for _, p := range good {
		if _, err := CleanRel(p); err != nil {
			t.Errorf("%q refused: %v", p, err)
		}
	}
	bad := []string{"", "/etc/passwd", "../x", "a/../b", "a/..", "..", ".", "./a", "a/./b", "a//b", "a/", "a\\b",
		"a\x00b", "a\nb", "a\x7fb", strings.Repeat("x", MaxName+1), strings.Repeat("a/", MaxPath)}
	for _, p := range bad {
		_, err := CleanRel(p)
		if err == nil || !errors.Is(err, ErrPath) {
			t.Errorf("%q accepted (err=%v)", p, err)
		}
	}
}

func hash(n byte) string { return strings.Repeat(string("0123456789abcdef"[n%16]), 64) }

func entry(p string) wire.Entry { return wire.Entry{Path: p, Mode: 0o644, Size: 1, Hash: hash(1)} }

func TestValidateManifest(t *testing.T) {
	if err := ValidateManifest([]wire.Entry{entry("a"), entry("b/c"), {Path: ".offload-bin/x", Mode: 0o755, Size: 1, Hash: hash(2)}}); err != nil {
		t.Fatal(err)
	}
	cases := map[string][]wire.Entry{
		"traversal":  {entry("../x")},
		"absolute":   {entry("/x")},
		"duplicate":  {entry("a"), entry("a")},
		"file-dir":   {entry("a"), entry("a/b")},
		"reserved":   {entry(".offload-out/x")},
		"bin-top":    {entry(".offload-bin")},
		"bad mode":   {{Path: "a", Mode: 0o4755, Size: 1, Hash: hash(1)}},
		"neg size":   {{Path: "a", Mode: 0o644, Size: -1, Hash: hash(1)}},
		"huge file":  {{Path: "a", Mode: 0o644, Size: MaxFile + 1, Hash: hash(1)}},
		"bad hash":   {{Path: "a", Mode: 0o644, Size: 1, Hash: "xyz"}},
		"upper hash": {{Path: "a", Mode: 0o644, Size: 1, Hash: strings.Repeat("A", 64)}},
	}
	for name, m := range cases {
		if err := ValidateManifest(m); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	var many []wire.Entry
	for i := 0; i <= MaxEntries; i++ {
		many = append(many, entry("f"+strings.Repeat("x", 3)+string(rune('a'+i%26))+strings.Repeat("y", i%7)+itoa(i)))
	}
	if err := ValidateManifest(many); !errors.Is(err, ErrLimit) {
		t.Errorf("too many entries: %v", err)
	}
	total := []wire.Entry{}
	for i := 0; i < 40; i++ {
		total = append(total, wire.Entry{Path: "f" + itoa(i), Mode: 0o644, Size: MaxFile, Hash: hash(1)})
	}
	if err := ValidateManifest(total); !errors.Is(err, ErrLimit) {
		t.Errorf("total size: %v", err)
	}
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var b []byte
	for ; i > 0; i /= 10 {
		b = append([]byte{byte('0' + i%10)}, b...)
	}
	return string(b)
}

// wellFormed states what a safe relative path is, without asking CleanRel: the
// fuzz oracles must not call the function they judge. It holds on every
// platform, and a backslash is refused because Windows reads it as a separator.
func wellFormed(p string) string {
	if p == "" {
		return "empty"
	}
	if len(p) > MaxPath {
		return "longer than MaxPath"
	}
	if p[0] == '/' {
		return "absolute"
	}
	for i := 0; i < len(p); i++ {
		switch c := p[i]; {
		case c == '\\':
			return "holds a backslash"
		case c < 0x20 || c == 0x7f:
			return "holds a control byte"
		}
	}
	for _, c := range strings.Split(p, "/") {
		switch {
		case c == "":
			return "has an empty component"
		case c == "." || c == "..":
			return "has a dot component"
		case len(c) > MaxName:
			return "has a component longer than MaxName"
		}
	}
	return ""
}

// FuzzCleanRel: whatever CleanRel accepts is a well-formed path under the
// independent definition above, and is returned unchanged.
func FuzzCleanRel(f *testing.F) {
	for _, s := range []string{"a/b", "../x", "a/../../b", "/abs", "a//b", ".offload-bin/x", "a\x00", "é",
		"a\\b", "..\\x", "C:\\x", "a\x1fb", "a\x7f", "a/./b", ".", ".."} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, p string) {
		got, err := CleanRel(p)
		if err != nil {
			return
		}
		if got != p {
			t.Fatalf("%q accepted but returned %q", p, got)
		}
		if why := wellFormed(p); why != "" {
			t.Fatalf("%q accepted, yet it %s", p, why)
		}
	})
}

// FuzzValidateManifest: an accepted manifest holds only well-formed paths, no
// reserved top directory, no duplicate, no file that is also a directory, only
// modes 644 and 755, sizes within the limits. Stated without CleanRel.
func FuzzValidateManifest(f *testing.F) {
	f.Add("a", "b/c", uint32(0o644), int64(3))
	f.Add("../a", "a", uint32(0o755), int64(-1))
	f.Add(".offload-out/x", "b", uint32(0o644), int64(1))
	f.Add(".offload-bin", "b", uint32(0o644), int64(1))
	f.Add("a", "a", uint32(0o644), int64(1))
	f.Add("a", "a/b", uint32(0o644), int64(1))
	f.Add("a\\b", "c", uint32(0o644), int64(1))
	f.Add("a", "b", uint32(0o4755), int64(1))
	f.Add("a", "b", uint32(0o644), int64(MaxFile+1))
	f.Fuzz(func(t *testing.T, p1, p2 string, mode uint32, size int64) {
		m := []wire.Entry{
			{Path: p1, Mode: mode, Size: size, Hash: hash(1)},
			{Path: p2, Mode: 0o644, Size: 1, Hash: hash(2)},
		}
		if ValidateManifest(m) != nil {
			return
		}
		set := map[string]bool{}
		var total int64
		for _, e := range m {
			if why := wellFormed(e.Path); why != "" {
				t.Fatalf("accepted %q, yet it %s", e.Path, why)
			}
			if top, _, _ := strings.Cut(e.Path, "/"); strings.HasPrefix(top, ".offload-") &&
				!(top == ".offload-bin" && strings.Contains(e.Path, "/")) {
				t.Fatalf("accepted %q in the reserved directory %q", e.Path, top)
			}
			if set[e.Path] {
				t.Fatalf("accepted %q twice", e.Path)
			}
			set[e.Path] = true
			if e.Mode != 0o644 && e.Mode != 0o755 {
				t.Fatalf("accepted %q with mode %o", e.Path, e.Mode)
			}
			if e.Size < 0 || e.Size > MaxFile {
				t.Fatalf("accepted %q with size %d", e.Path, e.Size)
			}
			total += e.Size
		}
		if total > MaxTotal {
			t.Fatalf("accepted a tree of %d bytes", total)
		}
		for p := range set {
			for i := 0; i < len(p); i++ {
				if p[i] == '/' && set[p[:i]] {
					t.Fatalf("accepted %q as both a file and a directory", p[:i])
				}
			}
		}
	})
}
