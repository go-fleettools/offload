package client

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// runMount runs mountScript as Provision sends it, with stand-ins for sudo,
// blkid, grep (the entry is absent), tee (appends to a file instead of
// /etc/fstab), mount and chown, and returns the exit status, what was written
// to the fstab stand-in and the chown arguments.
func runMount(t *testing.T, blkid string) (code int, fstab, chown string) {
	t.Helper()
	dir, home := t.TempDir(), t.TempDir()
	tab, ch := filepath.Join(dir, "fstab.out"), filepath.Join(dir, "chown.out")
	sec14Bin(t, dir, "sudo", `[ "$1" = -n ] && shift; exec "$@"`)
	sec14Bin(t, dir, "blkid", blkid)
	sec14Bin(t, dir, "grep", `exit 1`)
	sec14Bin(t, dir, "tee", `cat >> "`+tab+`"`)
	sec14Bin(t, dir, "mount", `exit 0`)
	sec14Bin(t, dir, "chown", `echo "$@" >> "`+ch+`"`)
	cmd := exec.Command("/bin/sh", "-ec", mountScript, "provision", "/dev/vdb")
	cmd.Env = []string{"PATH=" + dir + ":/bin:/usr/bin", "HOME=" + home}
	err := cmd.Run()
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(tab)
	c, _ := os.ReadFile(ch)
	return code, string(b), string(c)
}

// The fstab entry names the selected device by UUID, never by label, and the
// volume is mounted nosuid,nodev; chown does not follow a symlink.
func TestMountScriptByUUID(t *testing.T) {
	code, tab, ch := runMount(t, `echo 1234-ABCD`)
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	if !strings.HasPrefix(tab, "UUID=1234-ABCD ") || !strings.Contains(tab, " ext4 defaults,nosuid,nodev,nofail 0 2") {
		t.Errorf("fstab entry %q", tab)
	}
	if strings.Contains(tab, "LABEL=") {
		t.Errorf("fstab entry names a label: %q", tab)
	}
	if !strings.HasPrefix(ch, "-h ") {
		t.Errorf("chown arguments %q, want -h first", ch)
	}
}

func TestMountScriptRefusesNoUUID(t *testing.T) {
	for _, blkid := range []string{`exit 2`, `exit 0`, `echo 'a b'`, `echo 'x;y'`, `echo '$(id)'`} {
		code, tab, ch := runMount(t, blkid)
		if code != 7 || tab != "" || ch != "" {
			t.Errorf("blkid %q: exit %d, fstab %q, chown %q", blkid, code, tab, ch)
		}
	}
}

func TestChownScriptDoesNotFollowLinks(t *testing.T) {
	if !strings.Contains(chownScript, "chown -h ") {
		t.Errorf("chownScript %q", chownScript)
	}
}

// A ~/.cache that is missing is empty; one that holds an entry is not.
func TestCacheEmptyScriptCases(t *testing.T) {
	for _, c := range []struct {
		name  string
		files []string
		mk    bool
		code  int
	}{
		{"missing", nil, false, 0},
		{"empty", nil, true, 0},
		{"one hidden file", []string{".x"}, true, 5},
		{"one file", []string{"a"}, true, 5},
	} {
		home := t.TempDir()
		if c.mk {
			if err := os.Mkdir(filepath.Join(home, ".cache"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		for _, f := range c.files {
			if err := os.WriteFile(filepath.Join(home, ".cache", f), nil, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		cmd := exec.Command("/bin/sh", "-ec", cacheEmptyScript)
		cmd.Env = []string{"PATH=/bin:/usr/bin", "HOME=" + home}
		code := 0
		if ee, ok := cmd.Run().(*exec.ExitError); ok {
			code = ee.ExitCode()
		}
		if code != c.code {
			t.Errorf("%s: exit %d, want %d", c.name, code, c.code)
		}
	}
}

// Labels count over the whole tree, at any depth, and only the chosen disk may
// hold one.
func TestPickVolumeLabelTree(t *testing.T) {
	const blank = `{"name":"vdb","type":"disk","fstype":null,"label":null,"mountpoints":[null]}`
	for _, c := range []struct {
		name, doc string
		dev       string
		format    bool
		ok        bool
	}{
		{"blank only", `{"blockdevices":[` + blank + `]}`, "/dev/vdb", true, true},
		{"label deep in a tree",
			`{"blockdevices":[` + blank + `,{"name":"vdc","type":"disk","fstype":null,"label":null,"mountpoints":[null],"children":[{"name":"vdc1","type":"part","fstype":null,"label":null,"mountpoints":[null],"children":[{"name":"x","type":"lvm","fstype":"ext4","label":"offload-cache","mountpoints":[null]}]}]}]}`,
			"", false, false},
		{"labelled disk plus a labelled mounted disk",
			`{"blockdevices":[{"name":"vdb","type":"disk","fstype":"ext4","label":"offload-cache","mountpoints":[null]},{"name":"vdc","type":"disk","fstype":"ext4","label":"offload-cache","mountpoints":["/mnt"]}]}`,
			"", false, false},
		{"labelled disk alone", `{"blockdevices":[{"name":"vdb","type":"disk","fstype":"ext4","label":"offload-cache","mountpoints":[null]}]}`, "/dev/vdb", false, true},
		{"a top device with a folded duplicate mountpoints key",
			`{"blockdevices":[` + blank + `,{"name":"vdc","type":"disk","fstype":null,"label":null,"mountpoint` + "ſ" + `":[null],"mountpoints":["/m"]}]}`,
			"", false, false},
		{"a child whose label has the wrong type",
			`{"blockdevices":[` + blank + `,{"name":"vdc","type":"disk","fstype":null,"label":null,"mountpoints":[null],"children":[{"name":"vdc1","type":"part","fstype":null,"label":5,"mountpoints":[null]}]}]}`,
			"", false, false},
		{"a child with a folded duplicate key",
			`{"blockdevices":[` + blank + `,{"name":"vdc","type":"disk","fstype":null,"label":null,"mountpoints":[null],"children":[{"name":"vdc1","type":"part","fstype":null,"label":"offload-cache","l` + "ſ" + `abel":null,"mountpoints":[null]}]}]}`,
			"", false, false},
	} {
		dev, format, err := pickVolume([]byte(c.doc))
		if (err == nil) != c.ok || dev != c.dev || format != c.format {
			t.Errorf("%s: dev=%q format=%v err=%v", c.name, dev, format, err)
		}
	}
	// Nesting past the bound is refused, not followed.
	deep := `{"name":"z","type":"part","fstype":null,"label":null,"mountpoints":[null]}`
	for i := 0; i < 12; i++ {
		deep = `{"name":"z","type":"part","fstype":null,"label":null,"mountpoints":[null],"children":[` + deep + `]}`
	}
	if _, _, err := pickVolume([]byte(`{"blockdevices":[` + blank + `,` + deep + `]}`)); err == nil {
		t.Error("a tree nested 13 deep was followed")
	}
}

// Keys are folded the way encoding/json folds them (U+017F is s, U+212A is k),
// both for a repeat and for the required columns.
func TestCheckDeviceKeysFolding(t *testing.T) {
	for _, c := range []struct {
		doc string
		ok  bool
	}{
		{`{"mountpoints":[null],"fstype":null}`, true},
		{`{"MOUNTPOINTS":[null],"FsType":null}`, true},
		{`{"mountpoints":[null],"fstype":null,"mountpoint` + "ſ" + `":[null]}`, false},
		{`{"mountpoints":[null],"fstype":null,"f` + "ſ" + `type":null}`, false},
		{`{"mountpoints":[null],"fstype":null,"` + "K" + `":1,"k":2}`, false}, // the Kelvin sign folds to k
		{`{"mountpoint` + "ſ" + `":[null],"fstype":null}`, true},              // the folded spelling is the column
		{`{"mountpoints":[null]}`, false},
		{`{"fstype":null}`, false},
	} {
		err := checkDeviceKeys([]byte(c.doc))
		if (err == nil) != c.ok {
			t.Errorf("%s: err=%v, want ok=%v", c.doc, err, c.ok)
		}
	}
}

func TestFoldKey(t *testing.T) {
	for _, c := range [][2]string{{"mountpoints", "mountpointſ"}, {"fstype", "FSTYPE"}, {"k", "K"}} {
		if foldKey(c[0]) != foldKey(c[1]) {
			t.Errorf("%q and %q fold differently", c[0], c[1])
		}
	}
	if foldKey("a") == foldKey("b") {
		t.Error("a and b fold alike")
	}
}

func TestSSHPinsHostKeys(t *testing.T) {
	var s SSH
	a := strings.Join(s.base(), " ")
	if !strings.Contains(a, "StrictHostKeyChecking=yes") {
		t.Errorf("ssh options %q do not force StrictHostKeyChecking=yes", a)
	}
}
