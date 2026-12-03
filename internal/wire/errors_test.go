package wire

import (
	"bytes"
	"errors"
	"io"
	"testing"
)

var errBoom = errors.New("boom")

// failAfter accepts n writes, then fails every one.
type failAfter struct {
	n      int
	writes [][]byte
}

func (f *failAfter) Write(p []byte) (int, error) {
	if f.n <= 0 {
		return 0, errBoom
	}
	f.n--
	f.writes = append(f.writes, append([]byte(nil), p...))
	return len(p), nil
}

func TestWriteFramePropagatesWriterErrors(t *testing.T) {
	if err := WriteFrame(&failAfter{n: 0}, TExit, []byte("x")); !errors.Is(err, errBoom) {
		t.Fatalf("header write error = %v, want boom", err)
	}
	if err := WriteFrame(&failAfter{n: 1}, TExit, []byte("x")); !errors.Is(err, errBoom) {
		t.Fatalf("payload write error = %v, want boom", err)
	}
	// An empty payload is the header alone, and a failing second write
	// is never reached.
	w := &failAfter{n: 1}
	if err := WriteFrame(w, TExit, nil); err != nil {
		t.Fatalf("empty frame: %v", err)
	}
	if len(w.writes) != 1 || len(w.writes[0]) != 5 {
		t.Fatalf("empty frame wrote %d chunks, want only the 5-byte header", len(w.writes))
	}
}

// failFirst fails its first write only.
type failFirst struct{ calls int }

func (f *failFirst) Write(p []byte) (int, error) {
	f.calls++
	if f.calls == 1 {
		return 0, errBoom
	}
	return len(p), nil
}

func TestWriteFrameStopsAtAFailedHeader(t *testing.T) {
	w := &failFirst{}
	if err := WriteFrame(w, TExit, []byte("x")); !errors.Is(err, errBoom) {
		t.Fatalf("err = %v, want boom", err)
	}
	if w.calls != 1 {
		t.Fatalf("%d writes after a failed header, want none", w.calls-1)
	}
}

func TestWriteJSONRefusesUnmarshalable(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteJSON(&buf, TExit, make(chan int)); err == nil {
		t.Fatal("a channel marshalled")
	}
	if buf.Len() != 0 {
		t.Fatalf("a failed marshal wrote %d bytes", buf.Len())
	}
}

func TestReadFrameErrorsAreDistinct(t *testing.T) {
	// Nothing at all is a clean EOF; half a header is unexpected.
	if _, _, err := ReadFrame(bytes.NewReader(nil), 10); !errors.Is(err, io.EOF) {
		t.Fatalf("empty = %v, want EOF", err)
	}
	if _, _, err := ReadFrame(bytes.NewReader([]byte{1, 0}), 10); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("short header = %v, want unexpected EOF", err)
	}
}
