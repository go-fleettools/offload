package client

import (
	"context"
	"strings"
	"testing"
)

type noRemote struct{ t *testing.T }

func (n noRemote) Run(context.Context, []string) ([]byte, error) {
	n.t.Error("a remote command ran for an invalid plan")
	return nil, nil
}

func TestProvisionRefusesInvalidPlanBeforeAnyCommand(t *testing.T) {
	for _, p := range []Plan{
		{GoVersion: "1.27.5; id", GoSHA256: strings.Repeat("ab", 32)},
		{GoVersion: "1.27.5", GoSHA256: "ABC"},
		{GoVersion: "1.27.5", GoSHA256: strings.Repeat("AB", 32)},
	} {
		if _, err := Provision(t.Context(), noRemote{t}, p); err == nil {
			t.Errorf("%+v accepted", p)
		}
	}
}

func TestShQuote(t *testing.T) {
	for in, want := range map[string]string{
		"plain":    `'plain'`,
		"it's":     `'it'\''s'`,
		"$(id);ls": `'$(id);ls'`,
		"":         `''`,
	} {
		if got := shQuote(in); got != want {
			t.Errorf("shQuote(%q) = %s, want %s", in, got, want)
		}
	}
}

func TestSSHRunRefusesBadHost(t *testing.T) {
	for _, h := range []string{"", "-oProxyCommand=x", "a b", "h;x"} {
		if _, err := (&SSH{Host: h}).Run(t.Context(), []string{"true"}); err == nil {
			t.Errorf("host %q accepted", h)
		}
	}
	if _, err := (&SSH{Host: "ok"}).Run(t.Context(), nil); err == nil {
		t.Error("empty argv accepted")
	}
}

func TestGoArchiveSHA256(t *testing.T) {
	sha := strings.Repeat("ab", 32)
	doc := `[{"version":"go1.27.5","files":[{"filename":"go1.27.5.linux-amd64.tar.gz","os":"linux","arch":"amd64","kind":"archive","sha256":"` + sha + `"}]},
{"version":"go1.27.4","files":[{"filename":"go1.27.4.linux-amd64.tar.gz","os":"linux","arch":"amd64","kind":"archive","sha256":"` + strings.Repeat("cd", 32) + `"}]}]`
	got, err := GoArchiveSHA256(strings.NewReader(doc), "1.27.5")
	if err != nil || got != sha {
		t.Fatalf("%q %v", got, err)
	}
	if _, err := GoArchiveSHA256(strings.NewReader(doc), "1.27.6"); err == nil {
		t.Error("unknown version accepted")
	}
	if _, err := GoArchiveSHA256(strings.NewReader(strings.ToUpper(doc)), "1.27.5"); err == nil {
		t.Error("upper-case document accepted")
	}
}

func FuzzPickVolume(f *testing.F) {
	f.Add([]byte(`{"blockdevices":[{"name":"vdb","type":"disk","fstype":null,"mountpoints":[null]}]}`))
	f.Add([]byte(`{"blockdevices":[{"name":"vdb","type":"disk","children":null}]}`))
	f.Fuzz(func(t *testing.T, raw []byte) {
		dev, _, err := pickVolume(raw)
		if err == nil && !strings.HasPrefix(dev, "/dev/") {
			t.Fatalf("device %q", dev)
		}
		if err == nil && !devNameRE.MatchString(strings.TrimPrefix(dev, "/dev/")) {
			t.Fatalf("unsafe device %q", dev)
		}
	})
}

func FuzzGoArchiveSHA256(f *testing.F) {
	f.Add([]byte(`[{"version":"go1.27.5","files":[]}]`), "1.27.5")
	f.Fuzz(func(t *testing.T, raw []byte, v string) {
		sum, err := GoArchiveSHA256(strings.NewReader(string(raw)), v)
		if err == nil && !sha256RE.MatchString(sum) {
			t.Fatalf("sum %q", sum)
		}
	})
}
