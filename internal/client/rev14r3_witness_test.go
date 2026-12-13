package client

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// W1: the Refusal-Removed premise. A Token error from tokenError is NOT
// stored in dec.err, so a following Decode does not return it.
func TestRev14r3TokenErrorNotSticky(t *testing.T) {
	dec := json.NewDecoder(bytes.NewReader([]byte(`{1:2}`)))
	if _, err := dec.Token(); err != nil {
		t.Fatal(err)
	}
	_, terr := dec.Token()
	var v any
	derr := dec.Decode(&v)
	t.Logf("Token err=%v; following Decode err=%v (v=%v)", terr, derr, v)
	if terr == nil {
		t.Fatal("Token accepted a non-string key")
	}
	if derr != nil && derr.Error() == terr.Error() {
		t.Log("the default json package keeps the Token error (sticky); GOEXPERIMENT=nojsonv2 does not: checkDeviceKeys must not depend on it")
	}
}

// W1b: but the merged check still refuses that input.
func TestRev14r3MergedCheckStillRefuses(t *testing.T) {
	if err := checkDeviceKeys(json.RawMessage(`{1:2}`)); err == nil {
		t.Fatal("accepted")
	}
}

// W2: a key that encoding/json folds to "mountpoints" but strings.ToLower
// does not (U+017F LATIN SMALL LETTER LONG S) slips past the duplicate check.
func TestRev14r3FoldBypass(t *testing.T) {
	raw := []byte(`{"blockdevices":[{"name":"vdb","type":"disk","fstype":null,"label":null,"mountpoints":["/srv/data"],"mountpointſ":[null]}]}`)
	dev, format, err := pickVolume(raw)
	t.Logf("dev=%q format=%v err=%v", dev, format, err)
	if err == nil {
		t.Errorf("a disk lsblk reports mounted on /srv/data was picked (format=%v)", format)
	}
}

type scriptRemote struct{ calls [][]string }

func (s *scriptRemote) Run(_ context.Context, argv []string) ([]byte, error) {
	s.calls = append(s.calls, argv)
	switch {
	case argv[0] == "uname":
		return []byte("x86_64\n"), nil
	case argv[0] == "dpkg-query":
		// gcc held with apt-mark hold: installed, desired state "hold".
		return []byte("ii \nhi \nii \nii \n"), nil
	case strings.HasSuffix(argv[0], "/bin/go"):
		return []byte("go version go1.27.5 linux/amd64\n"), nil
	}
	return nil, nil
}

// W3: idempotence with a held, installed package.
func TestRev14r3HeldPackageIdempotence(t *testing.T) {
	r := &scriptRemote{}
	steps, err := Provision(context.Background(), r, Plan{GoVersion: "1.27.5", GoSHA256: strings.Repeat("a", 64)})
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range steps {
		if s.Name == "packages" && s.Changed {
			t.Errorf("all four packages installed (one held), yet: %+v; calls=%v", s, r.calls)
		}
	}
}
