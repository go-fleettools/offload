package cli

// Round-3 security review of PR #14: witnesses. Not committed.

import (
	"bufio"
	"io"
	"net"
	"strings"
	"testing"

	"github.com/go-fleettools/offload/internal/client"
)

// The HTTP/1.1 reason phrase is the peer's text. main prints ExitError.Msg as
// it is, so nothing of it may be a control character.
func TestSec14R3StatusLineEscapes(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				br := bufio.NewReader(c)
				for {
					l, err := br.ReadString('\n')
					if err != nil || l == "\r\n" {
						break
					}
				}
				io.WriteString(c, "HTTP/1.1 503 \x1b]0;owned\x07\x1b[2J\x1b[Hoffload: provisioned h\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
			}()
		}
	}()
	withURL(t, "http://"+ln.Addr().String()+"/")
	root := NewRoot(Deps{Remote: func(string, io.Writer) client.Remote { t.Error("remote used"); return nil }})
	root.SetArgs([]string{"provision", "--host", "h", "--go", "1.27.5"})
	root.SetOut(io.Discard)
	root.SetErr(io.Discard)
	err = root.Execute()
	if err == nil {
		t.Fatal("a 503 was accepted")
	}
	exitOf(t, err)
	if msg := err.Error(); strings.ContainsAny(msg, "\x1b\x07") {
		t.Errorf("the message main prints carries the peer's control characters: %q", msg)
	}
}
