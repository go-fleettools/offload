package client

import "testing"

func TestClean(t *testing.T) {
	for in, want := range map[string]string{
		"plain text\n\tok":     "plain text\n\tok",
		"\x1b[2Jgone":          "[2Jgone",
		"title\x1b]0;evil\x07": "title]0;evil",
		"a\rb":                 "ab",
		"c1\u009b31mred":       "c131mred",
		"del\x7fete":           "delete",
		"unicode é 日本":         "unicode é 日本",
	} {
		if got := clean(in); got != want {
			t.Errorf("clean(%q) = %q, want %q", in, got, want)
		}
	}
}
