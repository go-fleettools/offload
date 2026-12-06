package wire

import "strings"

// accountSchemes are the URL schemes whose userinfo names an account, not a
// secret: a login without a password is accepted on these only.
var accountSchemes = map[string]bool{
	"ssh": true, "sftp": true, "git+ssh": true, "ssh+git": true, "svn+ssh": true,
}

// hasPassword reports whether a userinfo carries a password: a colon, or its
// percent-encoded form (%3A, either case), which a URL parser decodes to one.
func hasPassword(userinfo string) bool {
	return strings.Contains(userinfo, ":") || strings.Contains(strings.ToLower(userinfo), "%3a")
}

// schemeBefore returns the lowercase scheme that ends at the end of s (the
// text before "://"): its trailing run of scheme characters.
func schemeBefore(s string) string {
	i := len(s)
	for i > 0 {
		c := s[i-1]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '+' || c == '-' || c == '.' {
			i--
			continue
		}
		break
	}
	return strings.ToLower(s[i:])
}
