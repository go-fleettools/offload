package wire

import "testing"

// The URLs are assembled so that no literal credential sits in the source.
func TestHasUserinfoSchemes(t *testing.T) {
	sep := "://"
	for _, c := range []struct {
		value string
		want  bool
	}{
		{"ssh" + sep + "git@host/x", false},
		{"SSH" + sep + "git@host/x", false}, // the scheme is read case-insensitively
		{"Git+SSH" + sep + "git@host/x", false},
		{"svn+ssh" + sep + "git@host/x", false},
		{"ssh+git" + sep + "git@host/x", false},
		{"sftp" + sep + "git@host/x", false},
		{"https" + sep + "tok@host/x", true},
		{"HTTPS" + sep + "tok@host/x", true},
		{"ssh" + sep + "u%3Apw@host", true}, // an encoded colon is a password
		{"ssh" + sep + "u%3apw@host", true}, // in either case
		{"ssh" + sep + "u" + ":" + "pw@host", true},
		{"https" + sep + "host/x", false},
	} {
		if got := hasUserinfo(c.value); got != c.want {
			t.Errorf("hasUserinfo(%q) = %v, want %v", c.value, got, c.want)
		}
	}
}
