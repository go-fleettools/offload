package client

// Round-3 security review of PR #14: witnesses. Not committed.

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// realMkfs runs mkfsScript with the REAL blkid and mkfs.ext4 of the machine on
// an image file; only sudo is a stand-in (it drops -n and execs).
func realMkfs(t *testing.T, img string) (code int, stderr string) {
	t.Helper()
	dir := t.TempDir()
	sec14Bin(t, dir, "sudo", `[ "$1" = -n ] && shift; exec "$@"`)
	cmd := exec.Command("/bin/sh", "-ec", mkfsScript, "provision", img)
	cmd.Env = []string{"PATH=" + dir + ":/usr/sbin:/sbin:/usr/bin:/bin"}
	var eb strings.Builder
	cmd.Stderr = &eb
	err := cmd.Run()
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return code, eb.String()
}

func needRealTools(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("needs linux blkid and mkfs.ext4")
	}
	for _, p := range []string{"blkid", "mkfs.ext4"} {
		found := false
		for _, d := range []string{"/usr/sbin", "/sbin", "/usr/bin", "/bin"} {
			if _, err := os.Stat(filepath.Join(d, p)); err == nil {
				found = true
			}
		}
		if !found {
			t.Skipf("%s is not installed here", p)
		}
	}
}

func sparse(t *testing.T, name string, size int64, at int64, data []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := f.Truncate(size); err != nil {
		t.Fatal(err)
	}
	if data != nil {
		if _, err := f.WriteAt(data, at); err != nil {
			t.Fatal(err)
		}
	}
	return p
}

func isExt4(t *testing.T, img string) bool {
	t.Helper()
	b := make([]byte, 2)
	f, err := os.Open(img)
	if err != nil {
		return false
	}
	defer f.Close()
	if _, err := f.ReadAt(b, 1024+56); err != nil {
		return false
	}
	return b[0] == 0x53 && b[1] == 0xef
}

// The guard against the real tools, not stand-ins.
func TestSec14R3RealBlkidGuard(t *testing.T) {
	needRealTools(t)

	blank := sparse(t, "blank.img", 64<<20, 0, nil)
	if code, se := realMkfs(t, blank); code != 0 || !isExt4(t, blank) {
		t.Fatalf("control: a blank image was not formatted: exit %d %q", code, se)
	}

	// The image just formatted now holds ext4: a second run must refuse it.
	before, _ := os.ReadFile(blank)
	if code, se := realMkfs(t, blank); code != 6 {
		t.Errorf("ext4 image: exit %d %q, want 6", code, se)
	}
	after, _ := os.ReadFile(blank)
	if !bytes.Equal(before, after) {
		t.Error("ext4 image was rewritten")
	}

	// A DOS partition table and nothing else.
	mbr := make([]byte, 512)
	copy(mbr[446:], []byte{0, 0, 0, 0, 0x83, 0, 0, 0, 0, 8, 0, 0, 0, 8, 0, 0})
	mbr[510], mbr[511] = 0x55, 0xaa
	pt := sparse(t, "pt.img", 64<<20, 0, mbr)
	code, se := realMkfs(t, pt)
	t.Logf("partition table only: exit %d %q", code, strings.TrimSpace(se))
	if code == 0 || isExt4(t, pt) {
		t.Errorf("an image with a partition table was formatted (exit %d)", code)
	}

	// A swap area written by the real mkswap (a hand-made signature is not
	// one: libblkid checks the header too).
	sw := sparse(t, "swap.img", 64<<20, 0, nil)
	if out, err := exec.Command("/sbin/mkswap", sw).CombinedOutput(); err != nil {
		t.Skipf("mkswap: %v %s", err, out)
	}
	code, se = realMkfs(t, sw)
	t.Logf("swap: exit %d %q", code, strings.TrimSpace(se))
	if code == 0 || isExt4(t, sw) {
		t.Errorf("an image with a swap signature was formatted (exit %d)", code)
	}
}

// What does the real blkid answer for a device it cannot open? The script
// promises that only "blkid says blank" licenses mkfs.
func TestSec14R3RealBlkidCannotOpen(t *testing.T) {
	needRealTools(t)
	missing := filepath.Join(t.TempDir(), "nope")
	code, se := realMkfs(t, missing)
	t.Logf("missing device: exit %d %q", code, strings.TrimSpace(se))
	if code != 7 && code != 6 {
		t.Errorf("a device blkid cannot open passed both probes: the script went on to mkfs (exit %d, %q)", code, strings.TrimSpace(se))
	}

	if os.Getuid() != 0 {
		locked := sparse(t, "locked.img", 64<<20, 1024+56, []byte{0x53, 0xef})
		if err := os.Chmod(locked, 0); err != nil {
			t.Fatal(err)
		}
		code, se = realMkfs(t, locked)
		t.Logf("unreadable device: exit %d %q", code, strings.TrimSpace(se))
		if code != 7 && code != 6 {
			t.Errorf("an unreadable device passed both probes (exit %d, %q)", code, strings.TrimSpace(se))
		}
	}
}

// cacheEmptyScript must refuse a ~/.cache it cannot list: "cannot read" is not
// "empty".
func TestSec14R3UnreadableCacheIsNotEmpty(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root reads everything")
	}
	home := t.TempDir()
	c := filepath.Join(home, ".cache")
	if err := os.Mkdir(c, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(c, "data"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(c, 0); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(c, 0o755)
	cmd := exec.Command("/bin/sh", "-ec", cacheEmptyScript)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + home}
	if err := cmd.Run(); err == nil {
		t.Error("a ~/.cache that holds a file but cannot be listed was reported empty (exit 0)")
	}
}

// encoding/json matches keys under Unicode simple folding, not only ASCII case:
// U+017F (long s) folds to s. checkDeviceKeys compares with strings.ToLower.
func TestSec14R3FoldedKeyShadowsFSType(t *testing.T) {
	for _, doc := range []string{
		`{"blockdevices":[{"name":"vdb","type":"disk","fstype":"xfs","f` + "ſ" + `type":null,"label":null,"mountpoints":[null]}]}`,
		`{"blockdevices":[{"name":"vdb","type":"disk","fstype":null,"label":null,"mountpoints":["/data"],"mountpoint` + "ſ" + `":[null]}]}`,
	} {
		dev, format, err := pickVolume([]byte(doc))
		if err == nil {
			t.Errorf("pickVolume chose %s (format=%v) from a document whose key is repeated under json's folding: %s", dev, format, doc)
		}
	}
}

// A second filesystem carrying the label, on a partition or a mounted disk, is
// not a candidate, yet `mount LABEL=offload-cache` may resolve to it.
func TestSec14R3DuplicateLabelElsewhere(t *testing.T) {
	doc := `{"blockdevices":[
 {"name":"vdb","type":"disk","fstype":null,"label":null,"mountpoints":[null]},
 {"name":"vdc","type":"disk","fstype":null,"label":null,"mountpoints":[null],"children":[{"name":"vdc1","type":"part","fstype":"ext4","label":"offload-cache","mountpoints":[null]}]}]}`
	dev, format, err := pickVolume([]byte(doc))
	if err == nil {
		t.Errorf("pickVolume chose %s (format=%v) although vdc1 already carries the label the mount resolves by", dev, format)
	}
}
