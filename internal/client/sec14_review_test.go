package client

// Security review of PR #14 — local reproductions only (fake programs, no host).

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func sec14Bin(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

// runMkfs runs mkfsScript exactly as Provision sends it (sh -ec SCRIPT provision
// DEV) with stand-ins for sudo, blkid and mkfs.ext4, and reports whether
// mkfs.ext4 was reached.
func runMkfs(t *testing.T, blkid string) (formatted bool, code int, stderr string) {
	return runMkfsDD(t, blkid, `exit 0`)
}

// runMkfsDD also stands in for dd, which the script uses to prove that the
// device can be read.
func runMkfsDD(t *testing.T, blkid, dd string) (formatted bool, code int, stderr string) {
	t.Helper()
	dir := t.TempDir()
	sec14Bin(t, dir, "dd", dd)
	marker := filepath.Join(dir, "FORMATTED")
	sec14Bin(t, dir, "sudo", `[ "$1" = -n ] && shift; exec "$@"`)
	sec14Bin(t, dir, "blkid", blkid)
	sec14Bin(t, dir, "mkfs.ext4", `echo "$@" > "`+marker+`"`)
	cmd := exec.Command("/bin/sh", "-ec", mkfsScript, "provision", "/dev/vdb")
	cmd.Env = []string{"PATH=" + dir + ":/bin:/usr/bin"}
	var eb strings.Builder
	cmd.Stderr = &eb
	err := cmd.Run()
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	_, serr := os.Stat(marker)
	return serr == nil, code, eb.String()
}

func TestSec14MkfsGuard(t *testing.T) {
	for _, c := range []struct {
		name, blkid string
		formatted   bool
		code        int
	}{
		{"control: blank device (blkid exit 2, no output)", `exit 2`, true, 0},
		{"control: ext4 present", `case "$*" in *" TYPE "*) echo ext4;; esac; exit 0`, false, 6},
		{"control: partition table present", `case "$*" in *PTTYPE*) echo gpt; exit 0;; *) exit 2;; esac`, false, 6},
		{"ambivalent probe (blkid exit 8, no output)", `echo "blkid: /dev/vdb: ambivalent result" >&2; exit 8`, false, 7},
		{"blkid error (exit 4, cannot open)", `echo "blkid: error: /dev/vdb: Permission denied" >&2; exit 4`, false, 7},
		{"blkid killed / absent (exit 127)", `exit 127`, false, 7},
		{"exit 0 with no output", `exit 0`, false, 7},
		{"exit 2 with output", `echo ext4; exit 2`, false, 7},
		{"TYPE blank but PTTYPE probe fails", `case "$*" in *PTTYPE*) exit 8;; *) exit 2;; esac`, false, 7},
	} {
		f, code, se := runMkfs(t, c.blkid)
		if f != c.formatted || code != c.code {
			t.Errorf("%s: formatted=%v exit=%d (want %v, %d) stderr=%q", c.name, f, code, c.formatted, c.code, strings.TrimSpace(se))
		}
	}
}

// blkid exits 2 with no output for a device it cannot open, exactly as it does
// for a blank one: the script must prove the device readable by itself, both
// before the probes and again right before mkfs.
func TestMkfsRequiresReadableDevice(t *testing.T) {
	// dd fails every time: never formatted.
	f, code, se := runMkfsDD(t, `exit 2`, `exit 1`)
	if f || code != 7 {
		t.Errorf("unreadable device: formatted=%v exit=%d stderr=%q", f, code, se)
	}
	// dd works once (before the probes), then the device vanishes: the second
	// read, right before mkfs, refuses.
	n := filepath.Join(t.TempDir(), "n")
	f, code, se = runMkfsDD(t, `exit 2`, `[ -e "`+n+`" ] && exit 1; : > "`+n+`"`)
	if f || code != 7 {
		t.Errorf("device gone before mkfs: formatted=%v exit=%d stderr=%q", f, code, se)
	}
}

// runProbe runs mountProbeScript against a stand-in mountpoint(1) and a HOME
// that has (or lacks) a .cache directory.
func runProbe(t *testing.T, mkCache bool, mountpoint string) int {
	t.Helper()
	return runProbeOn(t, mkCache, mountpoint, "ext4", "offload-cache", "$(id -u)")
}

// runProbeOn also stands in for findmnt (filesystem type fst), lsblk (label)
// and stat (owner uid) as they answer for the mounted ~/.cache.
func runProbeOn(t *testing.T, mkCache bool, mountpoint, fst, label, uid string) int {
	t.Helper()
	dir, home := t.TempDir(), t.TempDir()
	if mkCache {
		if err := os.Mkdir(filepath.Join(home, ".cache"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	sec14Bin(t, dir, "mountpoint", mountpoint)
	sec14Bin(t, dir, "findmnt", `case "$*" in *FSTYPE*) echo `+fst+`;; *) echo /dev/vdb;; esac`)
	sec14Bin(t, dir, "lsblk", `echo `+label)
	sec14Bin(t, dir, "stat", `echo `+uid)
	cmd := exec.Command("/bin/sh", "-ec", mountProbeScript)
	cmd.Env = []string{"PATH=" + dir + ":/bin:/usr/bin", "HOME=" + home}
	err := cmd.Run()
	if ee, ok := err.(*exec.ExitError); ok {
		return ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return 0
}

func TestMountProbeScript(t *testing.T) {
	for _, c := range []struct {
		name       string
		mkCache    bool
		mountpoint string
		want       int
	}{
		{"mount point", true, `exit 0`, 0},
		{"directory that is not a mount point", true, `exit 32`, 32},
		{"mountpoint errors out", true, `exit 1`, 13},
		{"mountpoint absent", true, `exit 127`, 13},
		{"no ~/.cache yet", false, `exit 1`, 10},
	} {
		if got := runProbe(t, c.mkCache, c.mountpoint); got != c.want {
			t.Errorf("%s: exit %d, want %d", c.name, got, c.want)
		}
	}
	for _, c := range []struct {
		name, fst, label, uid string
		want                  int
	}{
		{"tmpfs", "tmpfs", "offload-cache", "$(id -u)", 11},
		{"another ext4 disk", "ext4", "other", "$(id -u)", 11},
		{"unlabelled", "ext4", `""`, "$(id -u)", 11},
		{"right volume, root owned", "ext4", "offload-cache", "0123456", 12},
	} {
		if got := runProbeOn(t, true, `exit 0`, c.fst, c.label, c.uid); got != c.want {
			t.Errorf("%s: exit %d, want %d", c.name, got, c.want)
		}
	}
}

// dpkg-query output counts as installed only when every package reads "ii".
func TestAllInstalled(t *testing.T) {
	for _, c := range []struct {
		out  string
		n    int
		want bool
	}{
		{"ii \nii \nii \nii \n", 4, true},
		{"ii \nii \nii \nrc \n", 4, false},
		{"ii \nii \nii \n", 4, false},
		{"", 4, false},
		{"ii \nii \nii \nii \nii \n", 4, false},
		{"ii \nii \nii \nhi \n", 4, true}, // held and installed
		{"hi \nhi \nhi \nhi \n", 4, true},
		{"ii \nii \nii \niU \n", 4, false}, // unpacked, not configured
		{"ii \nii \nii \niF \n", 4, false}, // half-configured
		{"ii \nii \nii \nrc \n", 4, false},
		{"ii \nii \nii \nun \n", 4, false},
		{"ii \nii \nii \niiR\n", 4, false}, // error flag set
		{"ii \nii \nii \nhiR\n", 4, false},
		{"ii \nii \nii \nii\n", 4, false}, // short line
		{"ii \nii \nii \niii \n", 4, false},
	} {
		if got := allInstalled([]byte(c.out), c.n); got != c.want {
			t.Errorf("%q: %v, want %v", c.out, got, c.want)
		}
	}
}

// Hostile argv through SSH.Run: the ssh stand-in hands its last argument to a
// real shell, as sshd does.
func TestSec14RunQuoting(t *testing.T) {
	dir := t.TempDir()
	pwn := filepath.Join(dir, "PWNED")
	sec14Bin(t, dir, "ssh", `for a; do last=$a; done; exec /bin/sh -c "$last"`)
	evil := []string{"$(touch " + pwn + ")", "`touch " + pwn + "`", "'; touch " + pwn + "; '", "a\ntouch " + pwn, "\\'; touch " + pwn + " #"}
	out, err := (&SSH{Host: "h", Command: filepath.Join(dir, "ssh")}).Run(t.Context(), append([]string{"printf", "%s\\n"}, evil...))
	if err != nil {
		t.Fatal(err)
	}
	if _, e := os.Stat(pwn); e == nil {
		t.Fatal("INJECTION: marker created")
	}
	if string(out) != strings.Join(evil, "\n")+"\n" {
		t.Fatalf("argv not preserved: %q", out)
	}
}

func TestSec14HostEdges(t *testing.T) {
	dir := t.TempDir()
	ran := filepath.Join(dir, "RAN")
	sec14Bin(t, dir, "ssh", `echo "$@" > "`+ran+`"`)
	for _, h := range []string{
		"-oProxyCommand=touch x", "-oProxyCommand=x", "-v", "h\n", "h\n-oProxyCommand=x", "\nh", "h\x00", "h h", "h;id", "h$(id)", "h`id`",
		"h%h", "h/..", "ssh://h", "u@h -oX=y", "h=x", "é", strings.Repeat("a", 256), "", ".h", "@h", ":h",
	} {
		os.Remove(ran)
		_, err := (&SSH{Host: h, Command: filepath.Join(dir, "ssh")}).Run(t.Context(), []string{"true"})
		_, e := os.Stat(ran)
		if err == nil || e == nil {
			t.Errorf("host %q ACCEPTED (ssh ran=%v)", h, e == nil)
		}
	}
	for _, h := range []string{"u@-oProxyCommand", "a@-v", "h:-v", "_h", "u@h:22", strings.Repeat("a", 255)} {
		os.Remove(ran)
		_, err := (&SSH{Host: h, Command: filepath.Join(dir, "ssh")}).Run(t.Context(), []string{"true"})
		b, _ := os.ReadFile(ran)
		t.Logf("accepted=%v host=%.40q argv=%.200q", err == nil, h, b)
	}
}

// checkDeviceKeys is handed malformed input directly: each decoder error is
// a refusal, and none of them may read as a device.
func TestCheckDeviceKeysMalformed(t *testing.T) {
	for _, c := range []struct{ js, want string }{
		{``, "not an object"},
		{`[1]`, "not an object"},
		{`"x"`, "not an object"},
		{`{"mountpoints":`, "EOF"},
		{`{"a":1 x`, "after object key:value pair"},
		{`{"mountpoints":x,"fstype":null}`, "invalid character 'x' looking for beginning of value"},
		{`{"a":1,"A":2}`, "repeated"},
		{`{"fstype":null}`, `no "mountpoints"`},
		{`{"mountpoints":[]}`, `no "fstype"`},
	} {
		err := checkDeviceKeys(json.RawMessage(c.js))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q: err=%v, want %q", c.js, err, c.want)
		}
	}
	if err := checkDeviceKeys(json.RawMessage(`{"fstype":null,"MountPoints":[null]}`)); err != nil {
		t.Errorf("a whole device refused: %v", err)
	}
}

func TestSec14PickVolume(t *testing.T) {
	for _, c := range []struct {
		name, js string
		refuse   bool
	}{
		{"blank disk", `{"blockdevices":[{"name":"vdb","type":"disk","fstype":null,"label":null,"mountpoints":[null]}]}`, false},
		{"mounted root", `{"blockdevices":[{"name":"vda","type":"disk","fstype":null,"label":null,"mountpoints":["/"]}]}`, true},
		{"LVM PV", `{"blockdevices":[{"name":"vdb","type":"disk","fstype":"LVM2_member","label":null,"mountpoints":[null]}]}`, true},
		{"partitioned", `{"blockdevices":[{"name":"vdb","type":"disk","fstype":null,"label":null,"mountpoints":[null],"children":[{"name":"vdb1"}]}]}`, true},
		{"upper-case keys", `{"blockdevices":[{"NAME":"vdb","TYPE":"disk","FSTYPE":"xfs","MOUNTPOINTS":[null]}]}`, true},
		{"duplicate fstype key, last null", `{"blockdevices":[{"name":"vdb","type":"disk","fstype":"xfs","fstype":null,"mountpoints":[null]}]}`, true},
		{"duplicate key by case", `{"blockdevices":[{"name":"vdb","type":"disk","fstype":"xfs","FSTYPE":null,"mountpoints":[null]}]}`, true},
		{"duplicate mountpoints key, last unmounted", `{"blockdevices":[{"name":"vdb","type":"disk","fstype":null,"mountpoints":["/data"],"mountpoints":[null]}]}`, true},
		{"mountpoints column absent", `{"blockdevices":[{"name":"vdb","type":"disk","fstype":null}]}`, true},
		{"fstype column absent", `{"blockdevices":[{"name":"vdb","type":"disk","mountpoints":[null]}]}`, true},
		{"fstype of the wrong type", `{"blockdevices":[{"name":"vdb","type":"disk","fstype":5,"mountpoints":[null]}]}`, true},
		{"mountpoints of the wrong type", `{"blockdevices":[{"name":"vdb","type":"disk","fstype":null,"mountpoints":"/data"}]}`, true},
		{"device is not an object", `{"blockdevices":[7]}`, true},
		{"name with slash", `{"blockdevices":[{"name":"../sda","type":"disk","fstype":null,"mountpoints":[null]}]}`, true},
		{"name with option", `{"blockdevices":[{"name":"-f","type":"disk","fstype":null,"mountpoints":[null]}]}`, true},
		{"swap disk not active", `{"blockdevices":[{"name":"vdb","type":"disk","fstype":"swap","mountpoints":[null]}]}`, true},
		{"two blanks", `{"blockdevices":[{"name":"vdb","type":"disk","fstype":null,"mountpoints":[null]},{"name":"vdc","type":"disk","fstype":null,"mountpoints":[null]}]}`, true},
	} {
		dev, _, err := pickVolume([]byte(c.js))
		if (err != nil) != c.refuse {
			t.Errorf("%s: dev=%q err=%v, refuse=%v", c.name, dev, err, c.refuse)
		}
	}
}

func TestSec14Versions(t *testing.T) {
	for _, v := range []string{"1.27.5\n", "1.27.5 ", "1.27.5;id", "1.27.5/../x", "-1.2", "1.27.5$(id)", "1..2", "1.27rc1", ""} {
		if goVerRE.MatchString(v) {
			t.Errorf("version %q ACCEPTED", v)
		}
		if _, err := Provision(t.Context(), noRemote{t}, Plan{GoVersion: v, GoSHA256: strings.Repeat("a", 64)}); err == nil {
			t.Errorf("Provision accepted version %q", v)
		}
	}
	for _, s := range []string{strings.Repeat("a", 64) + "\n", strings.Repeat("A", 64), strings.Repeat("a", 63), strings.Repeat("a", 64) + " x"} {
		if sha256RE.MatchString(s) {
			t.Errorf("sha %q ACCEPTED", s)
		}
	}
}
