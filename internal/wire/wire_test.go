package wire

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"runtime"
	"strings"
	"testing"
)

func TestFrameRoundTrip(t *testing.T) {
	var b bytes.Buffer
	for _, p := range [][]byte{nil, []byte("x"), bytes.Repeat([]byte{7}, 100000)} {
		if err := WriteFrame(&b, TStdout, p); err != nil {
			t.Fatal(err)
		}
		typ, got, err := ReadFrame(&b, MaxFrame)
		if err != nil || typ != TStdout || !bytes.Equal(got, p) {
			t.Fatalf("round trip: %q %v", typ, err)
		}
	}
}

func TestReadFrameRefusesBeforeAllocating(t *testing.T) {
	// A header claiming 4 GiB followed by nothing: refused on the length alone.
	hdr := []byte{byte(TBlob), 0xff, 0xff, 0xff, 0xff}
	_, _, err := ReadFrame(bytes.NewReader(hdr), 1<<20)
	if !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("err = %v, want ErrFrameTooLarge", err)
	}
	// Within the limit but truncated: an unexpected EOF, not a hang.
	hdr = []byte{byte(TBlob), 0, 0, 1, 0}
	_, _, err = ReadFrame(bytes.NewReader(hdr), 1<<20)
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("err = %v, want unexpected EOF", err)
	}
}

// A header may claim up to MaxFrame while only a few bytes follow. The reader
// must allocate what arrives, not what is claimed: 64 such frames would cost
// 64 x MaxFrame if the buffer were sized from the header. The bound is
// TotalAlloc, an exact count under load. Run the bomb under a memory limit as
// well: GOMEMLIMIT=512MiB go test ./internal/wire (the Linux lane also sets
// ulimit -v; darwin refuses setrlimit for it, so there the GC limit stands
// alone).
func TestReadFrameAllocatesWhatArrivesNotWhatIsClaimed(t *testing.T) {
	hdr := []byte{byte(TBlob), 0, 0, 0, 0}
	binary.BigEndian.PutUint32(hdr[1:], MaxFrame)
	msg := append(append([]byte{}, hdr...), "0123456789"...)
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	for i := 0; i < 64; i++ {
		_, _, err := ReadFrame(bytes.NewReader(msg), MaxFrame)
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("err = %v, want unexpected EOF", err)
		}
	}
	runtime.ReadMemStats(&after)
	if got := after.TotalAlloc - before.TotalAlloc; got > 1<<20 {
		t.Fatalf("64 frames claiming %d bytes each, 10 bytes behind them, allocated %d bytes (limit 1 MiB)", MaxFrame, got)
	}
}

func TestReadFrameLimitIsTheCallers(t *testing.T) {
	var b bytes.Buffer
	_ = WriteFrame(&b, TStdout, make([]byte, 2000))
	if _, _, err := ReadFrame(&b, 1000); !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("err = %v", err)
	}
}

func TestWriteFrameRefusesOversize(t *testing.T) {
	if err := WriteFrame(io.Discard, TStdout, make([]byte, MaxFrame+1)); !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("err = %v", err)
	}
}

func TestDecodeJSONStrict(t *testing.T) {
	var h Hello
	if err := DecodeJSON([]byte(`{"op":"test","extra":1}`), &h); err == nil {
		t.Fatal("unknown field accepted")
	}
	if err := DecodeJSON([]byte(`{"op":"test"} {"op":"x"}`), &h); err == nil {
		t.Fatal("trailing value accepted")
	}
	if err := DecodeJSON([]byte(`{"op":"test"}`), &h); err != nil || h.Op != "test" {
		t.Fatalf("valid: %v", err)
	}
}

func TestCheckEnv(t *testing.T) {
	ok := []string{"GOEXPERIMENT", "GOAMD64", "CGO_ENABLED", "GOOS", "MYAPP_MODE", "GODEBUG"}
	for _, n := range ok {
		if err := CheckEnv(n, "1"); err != nil {
			t.Errorf("%s refused: %v", n, err)
		}
	}
	bad := []string{"PATH", "HOME", "GOFLAGS", "GOPROXY", "GOSUMDB", "GONOSUMDB", "GONOSUMCHECK", "GOINSECURE", "GOPRIVATE",
		"GOTOOLCHAIN", "LD_PRELOAD", "SSH_AUTH_SOCK", "GH_TOKEN", "GITHUB_TOKEN", "AWS_ACCESS_KEY_ID", "MY_API_KEY",
		"DB_PASSWORD", "lower", "1BAD", "", "A-B", "OFFLOAD_X", "GOCACHE", "GOMAXPROCS"}
	for _, n := range bad {
		if err := CheckEnv(n, "1"); err == nil {
			t.Errorf("%q accepted", n)
		}
	}
	if err := CheckEnv("OKNAME", "a\x00b"); err == nil {
		t.Error("NUL value accepted")
	}
	if err := CheckEnv("OKNAME", strings.Repeat("x", 5000)); err == nil {
		t.Error("huge value accepted")
	}
}

// FuzzReadFrame feeds arbitrary bytes to the decoder: it must never panic, and
// whatever it accepts must re-encode to the same bytes.
func FuzzReadFrame(f *testing.F) {
	var b bytes.Buffer
	_ = WriteFrame(&b, THello, []byte(`{"version":1,"op":"test"}`))
	f.Add(b.Bytes())
	f.Add([]byte{byte(TBlob), 0xff, 0xff, 0xff, 0xff})
	f.Add([]byte{})
	f.Add([]byte{byte(TStdout), 0, 0, 0, 3, 'a', 'b'})
	f.Fuzz(func(t *testing.T, data []byte) {
		typ, p, err := ReadFrame(bytes.NewReader(data), 1<<16)
		if err != nil {
			return
		}
		var out bytes.Buffer
		if err := WriteFrame(&out, typ, p); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(out.Bytes(), data[:out.Len()]) {
			t.Fatalf("re-encoding differs")
		}
		if got := binary.BigEndian.Uint32(out.Bytes()[1:5]); int(got) != len(p) {
			t.Fatalf("length field %d, payload %d", got, len(p))
		}
	})
}

// FuzzDecodeHello: arbitrary JSON never panics the strict decoder.
func FuzzDecodeHello(f *testing.F) {
	f.Add([]byte(`{"version":1,"op":"test","args":["./..."],"manifest":[{"path":"a","mode":420,"size":1,"hash":"00"}]}`))
	f.Add([]byte(`{`))
	f.Fuzz(func(t *testing.T, data []byte) {
		var h Hello
		_ = DecodeJSON(data, &h)
	})
}

// The README documents the deny-list; every entry must appear in it and the
// stale "allow-list" wording must not come back.
func TestReadmeListsEveryDeniedEnv(t *testing.T) {
	b, err := os.ReadFile("../../README.md")
	if err != nil {
		t.Fatal(err)
	}
	readme := string(b)
	if strings.Contains(readme, "allow-list") {
		t.Error("README calls the environment filter an allow-list; it is a deny-list")
	}
	for _, n := range DeniedEnvNames() {
		if !strings.Contains(readme, "`"+n+"`") {
			t.Errorf("README does not list denied name %s", n)
		}
	}
	for _, p := range DeniedEnvPrefixes() {
		if !strings.Contains(readme, "`"+p+"`") {
			t.Errorf("README does not list denied prefix %s", p)
		}
	}
	for _, s := range DeniedEnvSubstrings() {
		if !strings.Contains(readme, "`"+s+"`") {
			t.Errorf("README does not list denied substring %s", s)
		}
	}
	if strings.Contains(readme, "installs the matching agent and Go toolchain") {
		t.Error("README claims setup installs the Go toolchain")
	}
	if strings.Contains(readme, "escape sequences") {
		t.Error("README says escape sequences are removed; only ESC, C0, DEL and C1 characters are dropped")
	}
	for _, want := range []string{"ESC", "C1", "DEL"} {
		if !strings.Contains(readme, want) {
			t.Errorf("README does not state that %s is dropped from remote text", want)
		}
	}
}

// Any name containing PROXY is refused, and any value carrying URL userinfo is
// refused whatever the name.
func TestCheckEnvRefusesProxyNamesAndUserinfoValues(t *testing.T) {
	for _, n := range []string{"SOCKS_PROXY", "MY_PROXY_URL", "REQUESTS_PROXY"} {
		if err := CheckEnv(n, "v"); err == nil {
			t.Errorf("%s was accepted", n)
		}
	}
	scheme := "https" + "://"
	for _, v := range []string{scheme + "u:p@host/x", "a " + scheme + "u:p@h?q=1"} {
		if err := CheckEnv("MIRROR_URL", v); err == nil {
			t.Errorf("value %q was accepted", v)
		}
	}
	// A login alone is a credential where it can be a token (https://TOKEN@host),
	// and a password-less login is accepted only on the schemes naming an account.
	for _, v := range []string{scheme + "tok@host", scheme + "u@h?q=1", "git://tok@host", "x HTTP://tok@host", "ssh://git:pw@host", "sftp://u:p@host"} {
		if err := CheckEnv("MIRROR_URL", v); err == nil {
			t.Errorf("value %q was accepted", v)
		}
	}
	for _, v := range []string{scheme + "host/path@x", scheme + "host?mail=a@b", "plain@text", scheme + "host:80", "ssh://git@host", "sftp://git@host/x", "git+ssh://git@host"} {
		if err := CheckEnv("MIRROR_URL", v); err != nil {
			t.Errorf("value %q refused: %v", v, err)
		}
	}
}

// Names that carry a login, a cookie or a session never cross to the host.
func TestCheckEnvRefusesAuthCookieSessionNames(t *testing.T) {
	for _, n := range []string{
		"GOAUTH", "AUTHORIZATION", "OAUTH_TOKEN_X", "MY_AUTH", "COOKIE", "SESSION_ID", "XDG_SESSION_ID",
		"CURL_COOKIE_JAR", "NETRC", "MY_NETRC", "DATABASE_URL", "DSN", "DOCKER_HOST", "KUBECONFIG", "KUBE_CONTEXT",
		"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY", "FTP_PROXY", "http_proxy", "https_proxy", "no_proxy",
	} {
		if err := CheckEnv(n, "v"); err == nil {
			t.Errorf("%s was accepted", n)
		}
	}
	for _, n := range []string{"CGO_ENABLED", "GOOS", "LANG", "MYAPP_DEBUG"} {
		if err := CheckEnv(n, "v"); err != nil {
			t.Errorf("%s refused: %v", n, err)
		}
	}
}
