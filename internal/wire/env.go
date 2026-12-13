package wire

import (
	"fmt"
	"regexp"
	"strings"
)

var envName = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)

// deniedEnv are names the agent sets itself or that would weaken the sandbox
// of the run (checksum database, proxies, toolchain selection, loader).
var deniedEnv = map[string]bool{
	"PATH": true, "HOME": true, "SHELL": true, "USER": true, "LOGNAME": true,
	"TMPDIR": true, "GOTMPDIR": true, "PWD": true,
	"GOROOT": true, "GOPATH": true, "GOCACHE": true, "GOMODCACHE": true,
	"GOENV": true, "GOFLAGS": true, "GOTOOLCHAIN": true, "GOWORK": true,
	"GOPROXY": true, "GONOPROXY": true, "GOSUMDB": true, "GONOSUMDB": true,
	"GONOSUMCHECK": true, "GOINSECURE": true, "GOPRIVATE": true, "GOVCS": true,
	"GOMAXPROCS": true, "GOCACHEPROG": true, "GOEXE": true,
	"DATABASE_URL": true, "DSN": true,
	// A proxy URL may embed credentials (userinfo before the host) and names
	// the LOCAL network; the host has its own. Lowercase spellings never pass
	// envName. Any name containing PROXY is refused too (deniedSubstr).
	"HTTP_PROXY": true, "HTTPS_PROXY": true, "ALL_PROXY": true, "NO_PROXY": true, "FTP_PROXY": true,
}

var deniedPrefix = []string{"LD_", "DYLD_", "SSH_", "GH_", "GITHUB_", "GIT_", "AWS_", "AZURE_", "GOOGLE_", "OFFLOAD_", "DOCKER_", "KUBE"}

var deniedSubstr = []string{"TOKEN", "SECRET", "PASSWORD", "PASSWD", "CREDENTIAL", "PRIVATE", "KEY", "AUTH", "COOKIE", "SESSION", "NETRC", "PROXY"}

// DeniedEnvNames returns the exact names CheckEnv refuses (the README lists them).
func DeniedEnvNames() []string {
	out := make([]string, 0, len(deniedEnv))
	for n := range deniedEnv {
		out = append(out, n)
	}
	return out
}

// DeniedEnvPrefixes returns the prefixes CheckEnv refuses.
func DeniedEnvPrefixes() []string { return append([]string(nil), deniedPrefix...) }

// DeniedEnvSubstrings returns the substrings that mark a credential name.
func DeniedEnvSubstrings() []string { return append([]string(nil), deniedSubstr...) }

// CheckEnv reports whether NAME=value may cross to the remote run. Secrets
// never cross: names that look like credentials are refused, not filtered.
func CheckEnv(name, value string) error {
	if !envName.MatchString(name) {
		return fmt.Errorf("environment name %q is not NAME-shaped", name)
	}
	if deniedEnv[name] {
		return fmt.Errorf("environment %s is set by the agent and may not be forwarded", name)
	}
	for _, p := range deniedPrefix {
		if strings.HasPrefix(name, p) {
			return fmt.Errorf("environment %s (prefix %s) may not be forwarded", name, p)
		}
	}
	for _, s := range deniedSubstr {
		if strings.Contains(name, s) {
			return fmt.Errorf("environment %s looks like a credential and may not be forwarded", name)
		}
	}
	if len(value) > 4096 || strings.IndexByte(value, 0) >= 0 {
		return fmt.Errorf("environment %s has an oversized or NUL-bearing value", name)
	}
	if hasUserinfo(value) {
		return fmt.Errorf("environment %s carries a URL with embedded credentials and may not be forwarded", name)
	}
	return nil
}

// hasUserinfo reports whether value contains a URL whose authority carries a
// credential, whatever the variable is called: a password (a colon in the
// userinfo) on any scheme, or a login alone on any scheme but the account
// schemes (ssh, sftp, git+ssh, ssh+git, svn+ssh), where the login can be a token.
func hasUserinfo(value string) bool {
	for rest := value; ; {
		i := strings.Index(rest, "://")
		if i < 0 {
			return false
		}
		scheme := schemeBefore(rest[:i])
		rest = rest[i+3:]
		end := strings.IndexAny(rest, "/?# \t\r\n")
		if end < 0 {
			end = len(rest)
		}
		// user:password@ is a credential on any scheme. A login alone is one
		// too wherever the login can be a token (https://TOKEN@host); only
		// the schemes that name an account (ssh://git@host) may carry it.
		if at := strings.LastIndex(rest[:end], "@"); at >= 0 && (hasPassword(rest[:at]) || !accountSchemes[scheme]) {
			return true
		}
	}
}
