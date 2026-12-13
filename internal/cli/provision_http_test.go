package cli

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-fleettools/offload/internal/client"
)

func withURL(t *testing.T, u string) {
	t.Helper()
	old := goReleasesURL
	goReleasesURL = u
	t.Cleanup(func() { goReleasesURL = old })
}

func TestHTTPGoReleases(t *testing.T) {
	ok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "hello") }))
	defer ok.Close()
	withURL(t, ok.URL)
	rc, err := httpGoReleases(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(rc)
	if err := rc.Close(); err != nil || string(b) != "hello" {
		t.Fatalf("%q %v", b, err)
	}

	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "no", 500) }))
	defer bad.Close()
	withURL(t, bad.URL)
	if _, err := httpGoReleases(context.Background()); err == nil || !strings.Contains(err.Error(), "500") {
		t.Errorf("status 500: %v", err)
	}

	gone := httptest.NewServer(http.NotFoundHandler())
	u := gone.URL
	gone.Close()
	withURL(t, u)
	if rc, err := httpGoReleases(context.Background()); err == nil {
		rc.Close()
		t.Error("closed server answered")
	}

	withURL(t, "://bad url")
	if _, err := httpGoReleases(context.Background()); err == nil {
		t.Error("malformed URL accepted")
	}
}

func TestProvisionReleaseListUnavailable(t *testing.T) {
	root := NewRoot(Deps{
		Remote:     func(string, io.Writer) client.Remote { t.Error("remote used"); return nil },
		GoReleases: func(context.Context) (io.ReadCloser, error) { return nil, io.ErrUnexpectedEOF },
	})
	root.SetArgs([]string{"provision", "--host", "h", "--go", "1.27.5"})
	root.SetOut(io.Discard)
	root.SetErr(io.Discard)
	err := root.Execute()
	if err == nil || exitOf(t, err) != 77 || !strings.Contains(err.Error(), "cannot read the go.dev release list") {
		t.Fatal(err)
	}
}
