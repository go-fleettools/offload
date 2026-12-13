package cli

// Security review of PR #14 — local reproductions only (httptest).

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"

	"github.com/go-fleettools/offload/internal/client"
)

// An endless body: the read must stop at goReleasesLimit.
func TestSec14BodyBound(t *testing.T) {
	chunk := []byte(strings.Repeat(" ", 1<<20))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "[")
		for r.Context().Err() == nil {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	}))
	defer srv.Close()
	withURL(t, srv.URL)
	rc, err := httpGoReleases(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	n, _ := io.Copy(io.Discard, rc)
	rc.Close()
	t.Logf("endless body: read %d bytes (limit %d)", n, goReleasesLimit)
	if n > goReleasesLimit {
		t.Errorf("UNBOUNDED: %d", n)
	}

	// Through the decoder: an endless JSON array of releases.
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "[")
		el := []byte(strings.Repeat(`{"version":"go9.9.9","files":[{"filename":"x","os":"linux","arch":"amd64","kind":"archive","sha256":"x"}]},`, 4096))
		for r.Context().Err() == nil {
			if _, err := w.Write(el); err != nil {
				return
			}
		}
	}))
	defer srv2.Close()
	withURL(t, srv2.URL)
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	rc, err = httpGoReleases(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.GoArchiveSHA256(rc, "1.27.5")
	rc.Close()
	runtime.ReadMemStats(&after)
	t.Logf("endless array: err=%v, allocated %d MiB in total", err, (after.TotalAlloc-before.TotalAlloc)>>20)
	if err == nil {
		t.Error("endless list accepted")
	}
}

// "over HTTPS only": does an https origin redirecting to http get followed?
func TestSec14RedirectDowngrade(t *testing.T) {
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, `[{"version":"go1.27.5","files":[{"filename":"go1.27.5.linux-amd64.tar.gz","os":"linux","arch":"amd64","kind":"archive","sha256":"`+strings.Repeat("e", 64)+`"}]}]`)
	}))
	defer plain.Close()
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, plain.URL, http.StatusFound)
	}))
	defer tlsSrv.Close()
	old := http.DefaultClient
	http.DefaultClient = tlsSrv.Client()
	defer func() { http.DefaultClient = old }()
	withURL(t, tlsSrv.URL)
	rc, err := httpGoReleases(context.Background())
	if err == nil {
		rc.Close()
		t.Fatal("https->http redirect was followed")
	}
	if !strings.Contains(err.Error(), "refusing a redirect") {
		t.Errorf("refused for another reason: %v", err)
	}
}

// https->https redirects still work.
func TestRedirectKeepsHTTPS(t *testing.T) {
	var tlsSrv *httptest.Server
	tlsSrv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/a" {
			http.Redirect(w, r, tlsSrv.URL+"/b", http.StatusFound)
			return
		}
		io.WriteString(w, "ok")
	}))
	defer tlsSrv.Close()
	old := http.DefaultClient
	http.DefaultClient = tlsSrv.Client()
	defer func() { http.DefaultClient = old }()
	withURL(t, tlsSrv.URL+"/a")
	rc, err := httpGoReleases(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(rc)
	rc.Close()
	if string(b) != "ok" {
		t.Errorf("%q", b)
	}
}

// Ten redirects are followed, an eleventh request is not made.
func TestRedirectBound(t *testing.T) {
	for _, c := range []struct {
		redirects int
		ok        bool
	}{{9, true}, {10, false}} {
		n := 0
		var srv *httptest.Server
		srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if n < c.redirects {
				n++
				http.Redirect(w, r, srv.URL+"/next", http.StatusFound)
				return
			}
			io.WriteString(w, "ok")
		}))
		old := http.DefaultClient
		http.DefaultClient = srv.Client()
		withURL(t, srv.URL)
		rc, err := httpGoReleases(context.Background())
		http.DefaultClient = old
		srv.Close()
		if (err == nil) != c.ok {
			t.Errorf("%d redirects: err=%v, want ok=%v", c.redirects, err, c.ok)
		}
		if err == nil {
			rc.Close()
		} else if !strings.Contains(err.Error(), "10 redirects") {
			t.Errorf("%d redirects: %v", c.redirects, err)
		}
	}
}

// A plain-http URL is accepted by the fetcher itself (only the constant is https).
func TestSec14ChecksumShapes(t *testing.T) {
	for _, doc := range []string{
		`[{"version":"go1.27.5","files":[{"filename":"go1.27.5.linux-amd64.tar.gz","os":"linux","arch":"amd64","kind":"archive","sha256":""}]}]`,
		`[{"version":"go1.27.5","files":[{"filename":"go1.27.5.linux-amd64.tar.gz","os":"linux","arch":"amd64","kind":"archive"}]}]`,
		`[{"version":"go1.27.5","files":[{"filename":"go1.27.5.linux-amd64.tar.gz","os":"linux","arch":"amd64","kind":"archive","sha256":"` + strings.Repeat("a", 64) + `\n"}]}]`,
		`[{"version":"go1.27.5","files":[{"filename":"go1.27.5.linux-amd64.tar.gz","os":"linux","arch":"amd64","kind":"installer","sha256":"` + strings.Repeat("a", 64) + `"}]}]`,
		`[]`, `null`, `[null]`,
	} {
		sum, err := client.GoArchiveSHA256(strings.NewReader(doc), "1.27.5")
		if err == nil {
			t.Errorf("ACCEPTED %q -> %q", doc, sum)
		}
	}
}
