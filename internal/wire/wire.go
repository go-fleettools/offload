// Package wire is the framed protocol spoken over the ssh stdio pipe between
// the local client and the remote agent.
//
// Nothing user-controlled ever reaches a remote shell: the remote command is a
// fixed string, and everything else (operation, argv, environment, file
// manifest, file contents) travels as length-prefixed frames on stdin/stdout.
package wire

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// Version is the protocol version; the agent and the client must agree.
const Version = 1

// MaxFrame bounds the payload of one frame (64 MiB). A reader refuses a larger
// length before allocating anything.
const MaxFrame = 64 << 20

// Type is the one-byte frame tag.
type Type byte

// Frame types. Upper case direction: C = client to agent, A = agent to client.
const (
	TReady       Type = 'K' // A: agent is up (JSON Ready)
	THello       Type = 'H' // C: the request (JSON Hello)
	TNeed        Type = 'N' // A: hashes the store lacks (JSON Need)
	TBlob        Type = 'B' // C: 32-byte sha256 then the file bytes
	TEnd         Type = 'E' // C: upload finished
	TStdout      Type = 'S' // A: child stdout
	TStderr      Type = 'T' // A: child stderr
	TArtifact    Type = 'A' // A: chunk of a tar of result files
	TArtifactEnd Type = 'Z' // A: end of the artifact tar
	TExit        Type = 'X' // A: final status (JSON Exit)
	TRefuse      Type = 'R' // A: the request is refused (JSON Refuse)
	TCancel      Type = 'C' // C: stop the run
)

// Refusal and exit codes. Go itself exits 0, 1, 2 and 128+n, so 64..79 are
// ours and never mistaken for a go verdict.
const (
	CodeUsage       = 64
	CodeUnreachable = 71 // ssh could not reach the host
	CodeOverloaded  = 72 // the host is over its load threshold / has no idle core
	CodeBusy        = 73 // every offload slot is taken
	CodeRefused     = 74 // the request was refused (path, size, argument)
	CodeProtocol    = 75 // the agent misbehaved
	CodeOutput      = 76 // output limit exceeded
	CodeSetup       = 77 // the agent could not be installed
	// CodeDisk is the host's free disk space being under the floor. 78 and 79
	// are taken by offload startbench's own verdicts, so this one is 80: still
	// below 128, which is where go's 128+signal statuses begin.
	CodeDisk = 80
	// CodeNoVerdict is a delegate (offload test --delegate) that exited with a
	// status other than 0 or 1, was killed, or could not be started: it said
	// nothing about the tests. mutsweep reads every status but its -caught-exit
	// (1) as UNREAD.
	CodeNoVerdict = 81
)

// Entry is one file of the tree to materialise.
type Entry struct {
	Path string `json:"path"` // slash separated, relative, clean
	Mode uint32 `json:"mode"` // 0644 or 0755
	Size int64  `json:"size"`
	Hash string `json:"hash"` // hex sha256
}

// Hello is the request.
type Hello struct {
	Version   int               `json:"version"`
	Op        string            `json:"op"` // test fuzz bench build exec status
	Args      []string          `json:"args"`
	Env       map[string]string `json:"env,omitempty"`
	Cwd       string            `json:"cwd"` // relative to the tree root
	Go        string            `json:"go"`  // toolchain version, e.g. 1.27.4
	Cores     int               `json:"cores"`
	WaitSec   int               `json:"wait_sec"`
	MaxLoad   float64           `json:"max_load"`
	MaxOutput int64             `json:"max_output"`
	// MinFree is the free space, in bytes, the agent's state filesystem must
	// have for the run to start: 0 = the agent's default, negative = no check.
	MinFree  int64   `json:"min_free,omitempty"`
	Avoid    []int   `json:"avoid,omitempty"` // physical core indices never to use
	Manifest []Entry `json:"manifest"`
	BuildOut bool    `json:"build_out"` // build: return the binaries
}

// Ready is the agent's greeting.
type Ready struct {
	Version int     `json:"version"`
	Build   string  `json:"build"`
	Load1   float64 `json:"load1"`
}

// Need lists the hashes (hex) the agent store does not hold.
type Need struct {
	Hashes []string `json:"hashes"`
}

// Exit is the final status.
type Exit struct {
	Code     int    `json:"code"`
	Signal   string `json:"signal,omitempty"`
	Cores    []int  `json:"cores,omitempty"` // logical CPUs the run was pinned to
	QueuedMs int64  `json:"queued_ms"`
	RunMs    int64  `json:"run_ms"`
	Msg      string `json:"msg,omitempty"`
	Status   string `json:"status,omitempty"` // op status: human text
	Probe    *Probe `json:"probe,omitempty"`  // op probe
}

// Probe is what a client needs to choose among hosts.
type Probe struct {
	Load1   float64 `json:"load1"`
	Cores   int     `json:"cores"`   // physical cores
	Reserve int     `json:"reserve"` // of which never handed out
	Held    int     `json:"held"`    // cores locked by offload runs
	Idle    int     `json:"idle"`    // cores neither locked nor busy
	Free    int64   `json:"free"`    // bytes free for the cache; -1 = unreadable
	Go      bool    `json:"go"`      // the requested toolchain is there
	// Locked reports that the admission lock could not be taken: Held and Idle
	// were not counted.
	Locked bool `json:"locked,omitempty"`
}

// Refuse is a refusal with one of the Code constants.
type Refuse struct {
	Code int    `json:"code"`
	Msg  string `json:"msg"`
}

// ErrFrameTooLarge is returned for a frame longer than the reader's limit.
var ErrFrameTooLarge = errors.New("wire: frame too large")

// WriteFrame writes one frame. A payload above MaxFrame is an error.
func WriteFrame(w io.Writer, t Type, payload []byte) error {
	if len(payload) > MaxFrame {
		return ErrFrameTooLarge
	}
	var hdr [5]byte
	hdr[0] = byte(t)
	binary.BigEndian.PutUint32(hdr[1:], uint32(len(payload)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	if len(payload) == 0 {
		return nil
	}
	_, err := w.Write(payload)
	return err
}

// WriteJSON writes v as a JSON frame.
func WriteJSON(w io.Writer, t Type, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return WriteFrame(w, t, b)
}

// ReadFrame reads one frame, refusing a payload longer than max (and never
// more than MaxFrame) before reading it. The payload is read incrementally, so
// a lying length cannot make the reader allocate the claimed size.
func ReadFrame(r io.Reader, max uint32) (Type, []byte, error) {
	var hdr [5]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(hdr[1:])
	if n > max || n > MaxFrame {
		return 0, nil, fmt.Errorf("%w: %d bytes (limit %d)", ErrFrameTooLarge, n, min(max, MaxFrame))
	}
	var buf bytes.Buffer
	if _, err := io.CopyN(&buf, r, int64(n)); err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return 0, nil, err
	}
	return Type(hdr[0]), buf.Bytes(), nil
}

// DecodeJSON decodes a frame payload strictly (unknown fields are an error).
func DecodeJSON(p []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(p))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("wire: trailing data after JSON value")
	}
	return nil
}
