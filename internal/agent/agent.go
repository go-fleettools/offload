// Package agent is the remote half of offload: it reads one request from a
// framed stream, materialises the tree from a content-addressed store, waits
// for idle physical cores under a lock, runs the Go toolchain pinned to them
// and streams the output back.
package agent

import (
	"archive/tar"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-fleettools/offload/internal/tree"
	"github.com/go-fleettools/offload/internal/wire"
)

// Limits on a request, enforced before anything is run.
const (
	maxHello       = 16 << 20
	maxArgs        = 4096
	maxArgBytes    = 1 << 20
	maxArtifact    = 1 << 30
	maxArtifactCnt = 5000
	chunk          = 1 << 20
)

// Config carries everything the agent reads from the machine, so tests can
// substitute it.
type Config struct {
	Base      string                           // state directory (~/.cache/offload)
	Home      string                           // value of HOME for the run
	GoRoot    func(ver string) (string, error) // toolchain directory for a version
	Stat      func() (map[int]CPUStat, error)  // overrides reading ProcStat (tests)
	ProcStat  string                           // default /proc/stat
	LoadAvg   string                           // default /proc/loadavg
	SysCPU    string                           // default /sys/devices/system/cpu
	Topology  [][]int                          // physical cores; nil = read SysCPU
	Pin       func(cpus []int) []string        // command prefix pinning a run; nil = none
	Build     string                           // agent build, reported in Ready
	Sample    time.Duration                    // /proc/stat sampling window
	Poll      time.Duration                    // queue polling interval
	Reserve   int                              // physical cores offload never takes
	IdleBelow float64                          // a thread under this busy share is idle

	RunDirMax  int64         // byte cap on one run directory; 0 = DefaultRunDirMax
	GrowthPoll time.Duration // how often a live run directory's size is checked; 0 = 5s

	Free     func(path string) (uint64, error) // free bytes under path; nil = statfs (tests)
	Hostname func() (string, error)            // host name for the disk refusal; nil = os.Hostname
	Warn     func(string)                      // a one-line note when the free-disk check cannot run; nil = held back and sent as stderr after the upload
}

func (c *Config) defaults() {
	if c.ProcStat == "" {
		c.ProcStat = "/proc/stat"
	}
	if c.LoadAvg == "" {
		c.LoadAvg = "/proc/loadavg"
	}
	if c.SysCPU == "" {
		c.SysCPU = "/sys/devices/system/cpu"
	}
	if c.Sample == 0 {
		c.Sample = 400 * time.Millisecond
	}
	if c.Poll == 0 {
		c.Poll = time.Second
	}
	if c.IdleBelow == 0 {
		c.IdleBelow = 0.25
	}
	if c.RunDirMax == 0 {
		c.RunDirMax = DefaultRunDirMax
	}
	if c.GrowthPoll == 0 {
		c.GrowthPoll = 5 * time.Second
	}
	if c.GoRoot == nil {
		home := c.Home
		c.GoRoot = func(ver string) (string, error) {
			d := filepath.Join(home, "sdk", "go"+ver)
			if fi, err := os.Stat(filepath.Join(d, "bin", "go")); err != nil || fi.IsDir() {
				return "", fmt.Errorf("toolchain go%s is not installed at %s", ver, d)
			}
			return d, nil
		}
	}
}

// TasksetPin pins with taskset(1).
func TasksetPin(cpus []int) []string {
	s := make([]string, len(cpus))
	for i, c := range cpus {
		s[i] = strconv.Itoa(c)
	}
	return []string{"/usr/bin/taskset", "-c", strings.Join(s, ",")}
}

type out struct {
	mu sync.Mutex
	w  io.Writer
}

func (o *out) frame(t wire.Type, p []byte) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	return wire.WriteFrame(o.w, t, p)
}

func (o *out) json(t wire.Type, v any) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	return wire.WriteJSON(o.w, t, v)
}

func (o *out) refuse(code int, format string, a ...any) error {
	return o.json(wire.TRefuse, wire.Refuse{Code: code, Msg: fmt.Sprintf(format, a...)})
}

// limiter caps the bytes streamed back and cancels the run on a breach.
type limiter struct {
	used, max int64
	over      atomic.Bool
	cancel    context.CancelFunc
}

type streamWriter struct {
	o *out
	t wire.Type
	l *limiter
}

func (s *streamWriter) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		c := min(len(p), 32<<10)
		if atomic.AddInt64(&s.l.used, int64(c)) > s.l.max {
			if s.l.over.CompareAndSwap(false, true) {
				s.l.cancel()
			}
			return n, nil // swallow: the run is being killed
		}
		if err := s.o.frame(s.t, p[:c]); err != nil {
			return 0, err
		}
		p = p[c:]
	}
	return n, nil
}

// watchGrowth stops a run whose directory outgrows max bytes, the way the
// limiter stops one that prints too much: it sets grew and cancels the run.
// The returned stop ends the watcher, waits for it and returns the last size
// it measured (0 if none), which is the size that stopped the run when grew is
// set; math.MaxInt64 is a tree treeSize could not measure, which counts as over
// any cap (see growthMessage).
func watchGrowth(dir string, max int64, every time.Duration, grew *atomic.Bool, cancel context.CancelFunc) (stop func() int64) {
	quit := make(chan struct{})
	done := make(chan struct{})
	var seen int64 // written by the watcher only, read after done is closed
	measure := func(dir string) (int64, time.Time) {
		size, newest := treeSize(dir)
		seen = size
		return size, newest
	}
	go func() {
		defer close(done)
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-quit:
				return
			case <-t.C:
				if size, _ := measure(dir); size > max {
					grew.Store(true)
					cancel()
					return
				}
			}
		}
	}()
	return func() int64 {
		close(quit)
		<-done
		return seen
	}
}

// growthMessage is the exit message of a run its directory watcher stopped.
// A saturated size was never measured: saying the directory "grew past 4 GiB"
// then sends the caller looking for gigabytes when the tree is only deep (a
// test that nests 450 directories) or has too many entries.
func growthMessage(seen, max int64) string {
	if seen == math.MaxInt64 {
		return fmt.Sprintf("the run directory could not be measured (more than %d entries, %d or more nested directory levels, or an entry the system cannot measure), so it counts as over the %d-byte cap; the run was stopped", maxTreeEntries, maxTreeDepth, max)
	}
	return fmt.Sprintf("the run directory grew past %d bytes (%d measured); the run was stopped", max, seen)
}

var goVersion = regexp.MustCompile(`^[0-9]{1,2}\.[0-9]{1,3}(\.[0-9]{1,3})?$`)

func validateHello(h *wire.Hello) error {
	if h.Version != wire.Version {
		return fmt.Errorf("protocol version %d, agent speaks %d", h.Version, wire.Version)
	}
	switch h.Op {
	case "test", "fuzz", "bench", "build", "exec", "status", "probe":
	default:
		return fmt.Errorf("unknown operation %q", h.Op)
	}
	if len(h.Args) > maxArgs {
		return fmt.Errorf("%d arguments (limit %d)", len(h.Args), maxArgs)
	}
	var n int
	for _, a := range h.Args {
		n += len(a)
		if strings.IndexByte(a, 0) >= 0 {
			return errors.New("an argument holds a NUL byte")
		}
	}
	if n > maxArgBytes {
		return fmt.Errorf("arguments total %d bytes (limit %d)", n, maxArgBytes)
	}
	for k, v := range h.Env {
		if err := wire.CheckEnv(k, v); err != nil {
			return err
		}
	}
	if h.Cwd != "" && h.Cwd != "." {
		if _, err := tree.CleanRel(h.Cwd); err != nil {
			return err
		}
	}
	if !goVersion.MatchString(h.Go) {
		return fmt.Errorf("toolchain version %q", h.Go)
	}
	if h.Cores < 1 || h.Cores > 64 {
		return fmt.Errorf("cores %d out of range 1..64", h.Cores)
	}
	if h.WaitSec < 0 || h.WaitSec > 24*3600 {
		return fmt.Errorf("wait %ds out of range", h.WaitSec)
	}
	if h.MaxOutput < 1<<10 || h.MaxOutput > 4<<30 {
		return fmt.Errorf("max output %d out of range", h.MaxOutput)
	}
	if h.MinFree > maxMinFree {
		return fmt.Errorf("min free %d out of range", h.MinFree)
	}
	if h.Op == "exec" {
		// With no argument the binary is empty, which is under no directory.
		var bin string
		if len(h.Args) > 0 {
			bin = h.Args[0]
		}
		if !strings.HasPrefix(bin, ".offload-bin/") {
			return fmt.Errorf("exec binary %q is not under .offload-bin/", bin)
		}
		if _, err := tree.CleanRel(bin); err != nil {
			return err
		}
	}
	return nil
}

// Serve speaks the protocol on in/w until the run is over. A refusal is a
// normal outcome and returns nil; an error means the stream broke.
func Serve(ctx context.Context, in io.Reader, w io.Writer, cfg Config) error {
	cfg.defaults()
	o := &out{w: w}
	load, _ := readLoad(cfg)
	if err := o.json(wire.TReady, wire.Ready{Version: wire.Version, Build: cfg.Build, Load1: load}); err != nil {
		return err
	}
	t, p, err := wire.ReadFrame(in, maxHello)
	if err != nil {
		return err
	}
	if t != wire.THello {
		return o.refuse(wire.CodeProtocol, "expected a request, got frame %q", byte(t))
	}
	var h wire.Hello
	if err := wire.DecodeJSON(p, &h); err != nil {
		return o.refuse(wire.CodeProtocol, "bad request: %v", err)
	}
	if err := validateHello(&h); err != nil {
		return o.refuse(wire.CodeRefused, "%v", err)
	}
	if h.Op == "status" {
		return o.json(wire.TExit, wire.Exit{Status: statusText(cfg)})
	}
	if h.Op == "probe" {
		err := o.json(wire.TExit, wire.Exit{Probe: probe(cfg, &h)})
		// A host under the floor is passed over by the client, so it would get
		// no run and never trim its cache: trim it here, after the answer.
		if checkFree(cfg, &h) != nil && closeState(cfg.Base) == nil {
			maybeGC(cfg.Base, func(trim func() error) error { return whileIdle(&cfg, trim) }, gcFreeBound(cfg, &h))
		}
		return err
	}
	if err := tree.ValidateManifest(h.Manifest); err != nil {
		return o.refuse(wire.CodeRefused, "%v", err)
	}
	goRoot, err := cfg.GoRoot(h.Go)
	if err != nil {
		return o.refuse(wire.CodeRefused, "%v", err)
	}
	if err := os.MkdirAll(cfg.Base, 0o700); err != nil {
		return o.refuse(wire.CodeProtocol, "state directory: %v", err)
	}
	// Before anything is read from it or made in it, and before the upload.
	if err := closeState(cfg.Base); err != nil {
		return o.refuse(wire.CodeProtocol, "%v", err)
	}
	maybeGC(cfg.Base, func(trim func() error) error { return whileIdle(&cfg, trim) }, gcFreeBound(cfg, &h))
	// Before the upload, the run directory and the build: a full disk makes the
	// run void, and the caller can still pick another host.
	// The client reads only a refusal, an exit or the upload request before the
	// upload, so a note about the check is held back and sent after it.
	var note string
	if cfg.Warn == nil {
		cfg.Warn = func(s string) { note += s }
	}
	if re := checkFree(cfg, &h); re != nil {
		return o.refuse(re.code, "%s", re.msg)
	}

	st := store{cfg.Base}
	if err := receive(in, o, st, h.Manifest); err != nil {
		var re *refusal
		if errors.As(err, &re) {
			return o.refuse(re.code, "%s", re.msg)
		}
		return err
	}
	if note != "" {
		_ = o.frame(wire.TStderr, []byte(note))
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() { // a cancel frame or a closed stream stops the run
		for {
			t, _, err := wire.ReadFrame(in, chunk)
			if err != nil || t == wire.TCancel {
				cancel()
				return
			}
		}
	}()

	queued := time.Now()
	lease, code, err := acquire(runCtx, cfg, &h, func(msg string) {
		_ = o.frame(wire.TStderr, []byte("offload: "+msg+"\n"))
	})
	if err != nil {
		if runCtx.Err() != nil {
			return nil
		}
		return o.refuse(code, "%v", err)
	}
	defer lease.release()
	queuedMs := time.Since(queued).Milliseconds()

	runDir := filepath.Join(cfg.Base, "runs", randName())
	if err := os.MkdirAll(filepath.Dir(runDir), 0o700); err != nil {
		return o.refuse(wire.CodeProtocol, "run directory: %v", err)
	}
	// Mkdir, not MkdirAll: one already there is not this run's.
	if err := os.Mkdir(runDir, 0o700); err != nil {
		return o.refuse(wire.CodeProtocol, "run directory: %v", err)
	}
	// The lock is what tells GC this run is alive (see runHeld); it lasts until
	// the agent exits, and the kernel drops it if the agent dies. It is released
	// AFTER the directory is removed, so it covers the removal.
	runLock := lockRun(runDir)
	defer func() {
		_ = removeTree(runDir)
		runLock.release()
	}()
	// Fallback for a GC that cannot read the lock: it judges the directory by its
	// mtime, which only changes when an entry is added; keep it fresh.
	stopKeep := keepFresh(runDir, runKeepEvery)
	defer stopKeep()
	for _, d := range []string{"tmp", ".offload-out"} {
		if err := os.Mkdir(filepath.Join(runDir, d), 0o700); err != nil {
			return o.refuse(wire.CodeProtocol, "%v", err)
		}
	}
	tr := filepath.Join(runDir, "tree")
	if err := os.Mkdir(tr, 0o700); err != nil {
		return o.refuse(wire.CodeProtocol, "%v", err)
	}
	if err := st.materialize(h.Manifest, tr); err != nil {
		return o.refuse(wire.CodeRefused, "materialise: %v", err)
	}
	cwd := tr
	if h.Cwd != "" && h.Cwd != "." {
		cwd = filepath.Join(tr, filepath.FromSlash(h.Cwd))
	}
	if err := os.MkdirAll(cwd, 0o700); err != nil {
		return o.refuse(wire.CodeRefused, "cwd: %v", err)
	}

	outDir := filepath.Join(runDir, ".offload-out")
	argv := buildArgv(&h, filepath.Join(goRoot, "bin", "go"), tr, outDir)
	cpus := lease.cpus
	if h.Op == "bench" && len(cpus) > 1 {
		cpus = lease.cpus[:1] // one thread, the sibling stays quiet
	}
	if cfg.Pin != nil {
		argv = append(cfg.Pin(cpus), argv...)
	}

	lim := &limiter{max: h.MaxOutput, cancel: cancel}
	cmd := exec.CommandContext(runCtx, argv[0], argv[1:]...)
	cmd.Dir = cwd
	cmd.Env = runEnv(cfg, &h, goRoot, runDir, len(cpus))
	cmd.Stdout = &streamWriter{o, wire.TStdout, lim}
	cmd.Stderr = &streamWriter{o, wire.TStderr, lim}
	cmd.SysProcAttr = groupAttr()
	cmd.Cancel = func() error { return terminateGroup(cmd.Process.Pid) }
	cmd.WaitDelay = 5 * time.Second

	start := time.Now()
	res := wire.Exit{Cores: cpus, QueuedMs: queuedMs}
	var grew atomic.Bool
	var seen int64
	if err := cmd.Start(); err != nil {
		res.Code, res.Msg = 127, err.Error()
	} else {
		stopWatch := watchGrowth(runDir, cfg.RunDirMax, cfg.GrowthPoll, &grew, cancel)
		werr := cmd.Wait()
		seen = stopWatch()
		_ = killGroup(cmd.Process.Pid) // stragglers of the group
		res.Code, res.Signal = exitStatus(cmd.ProcessState, werr)
	}
	res.RunMs = time.Since(start).Milliseconds()
	if lim.over.Load() {
		res.Code, res.Msg = wire.CodeOutput, fmt.Sprintf("output exceeded %d bytes; the run was stopped", h.MaxOutput)
	} else if grew.Load() {
		res.Code, res.Msg = wire.CodeOutput, growthMessage(seen, cfg.RunDirMax)
	}

	if err := sendArtifacts(o, &h, tr, outDir); err != nil {
		res.Msg = strings.TrimSpace(res.Msg + " artifacts: " + err.Error())
	}
	return o.json(wire.TExit, res)
}

func readLoad(cfg Config) (float64, error) {
	f, err := openRead(cfg.LoadAvg)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	return ParseLoad1(f)
}

// randName names a run directory; tests substitute a fixed name.
var randName = func() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// maybeGC runs the GC at most once an hour; opts adjust the policy (the build
// cache bound needs the request's free-space floor).
func maybeGC(base string, quiesce func(trim func() error) error, opts ...func(*GCPolicy)) {
	stamp := filepath.Join(base, "gc.stamp")
	if fi, err := os.Stat(stamp); err == nil && time.Since(fi.ModTime()) < time.Hour {
		return
	}
	l, err := tryLock(filepath.Join(base, "gc.lock"))
	if err != nil || l == nil {
		return
	}
	defer l.release()
	touchStamp(stamp)
	p := DefaultGC
	p.Quiesce = quiesce
	for _, o := range opts {
		o(&p)
	}
	_ = GC(base, time.Now(), p)
}

type refusal struct {
	code int
	msg  string
}

func (r *refusal) Error() string { return r.msg }

// receive answers with the hashes the store lacks and ingests the blobs.
func receive(in io.Reader, o *out, st store, m []wire.Entry) error {
	want := map[string]int64{}
	var need []string
	for _, e := range m {
		if _, dup := want[e.Hash]; dup {
			continue
		}
		if st.has(e.Hash) {
			// A run may queue for hours before it materialises; marking the
			// object recently used keeps another request's GC from taking it.
			st.touch(e.Hash)
			continue
		}
		want[e.Hash] = e.Size
		need = append(need, e.Hash)
	}
	if err := o.json(wire.TNeed, wire.Need{Hashes: need}); err != nil {
		return err
	}
	for {
		t, p, err := wire.ReadFrame(in, wire.MaxFrame)
		if err != nil {
			return err
		}
		switch t {
		case wire.TEnd:
			if len(want) != 0 {
				return &refusal{wire.CodeProtocol, fmt.Sprintf("upload ended with %d blobs missing", len(want))}
			}
			return nil
		case wire.TBlob:
			if len(p) < 32 {
				return &refusal{wire.CodeProtocol, "short blob frame"}
			}
			h := hex.EncodeToString(p[:32])
			size, ok := want[h]
			if !ok {
				return &refusal{wire.CodeProtocol, "blob " + h + " was not requested"}
			}
			if int64(len(p)-32) != size {
				return &refusal{wire.CodeRefused, "blob " + h + " has the wrong size"}
			}
			if err := st.put(h, p[32:]); err != nil {
				return &refusal{wire.CodeRefused, err.Error()}
			}
			delete(want, h)
		case wire.TCancel:
			return errors.New("cancelled during upload")
		default:
			return &refusal{wire.CodeProtocol, fmt.Sprintf("unexpected frame %q during upload", byte(t))}
		}
	}
}

func buildArgv(h *wire.Hello, goBin, tr, outDir string) []string {
	switch h.Op {
	case "test", "fuzz":
		return append([]string{goBin, "test"}, h.Args...)
	case "bench":
		return append([]string{goBin, "test", "-run=^$", "-bench=.", "-benchmem"}, h.Args...)
	case "build":
		a := []string{goBin, "build"}
		if h.BuildOut {
			a = append(a, "-o", outDir+"/")
		}
		return append(a, h.Args...)
	default: // exec
		return append([]string{filepath.Join(tr, filepath.FromSlash(h.Args[0]))}, h.Args[1:]...)
	}
}

func runEnv(cfg Config, h *wire.Hello, goRoot, runDir string, ncpu int) []string {
	e := []string{
		"HOME=" + cfg.Home,
		"PATH=" + filepath.Join(goRoot, "bin") + ":/usr/local/bin:/usr/bin:/bin",
		"LANG=C.UTF-8",
		"GOROOT=" + goRoot,
		"GOENV=off",
		"GOTOOLCHAIN=local",
		"GOFLAGS=",
		"GOCACHE=" + filepath.Join(cfg.Base, "gocache"),
		"GOMODCACHE=" + filepath.Join(cfg.Base, "gomod"),
		"GOPATH=" + filepath.Join(cfg.Base, "gopath"),
		"TMPDIR=" + filepath.Join(runDir, "tmp"),
		"GOMAXPROCS=" + strconv.Itoa(ncpu),
	}
	keys := make([]string, 0, len(h.Env))
	for k := range h.Env {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		e = append(e, k+"="+h.Env[k])
	}
	return e
}

func exitStatus(ps *os.ProcessState, werr error) (int, string) {
	if ps == nil {
		return 127, ""
	}
	if n, name, ok := killedBy(ps); ok {
		return 128 + n, name
	}
	if c := ps.ExitCode(); c >= 0 {
		return c, ""
	}
	_ = werr
	return 1, ""
}

// sendArtifacts returns files a run produced that the caller must keep: for
// fuzz, new corpus entries under testdata/fuzz (a failing input is the whole
// point of fuzzing); for a build with -o, the binaries.
func sendArtifacts(o *out, h *wire.Hello, tr, outDir string) error {
	var root string
	var rels []string
	switch {
	case h.Op == "fuzz":
		root = tr
		known := map[string]bool{}
		for _, e := range h.Manifest {
			known[e.Path] = true
		}
		_ = safeWalk(tr, func(p string, d fs.DirEntry, err error) error {
			if err != nil || !d.Type().IsRegular() {
				return nil
			}
			rel, _ := filepath.Rel(tr, p) // p comes from walking tr, so it is under it
			rel = filepath.ToSlash(rel)
			if !known[rel] && (strings.HasPrefix(rel, "testdata/fuzz/") || strings.Contains(rel, "/testdata/fuzz/")) {
				if _, err := tree.CleanRel(rel); err == nil {
					rels = append(rels, rel)
				}
			}
			return nil
		})
	case h.Op == "build" && h.BuildOut:
		root = outDir
		ents, err := safeReadDir(outDir)
		if err != nil {
			return err
		}
		for _, e := range ents {
			if e.Type().IsRegular() {
				rels = append(rels, e.Name())
			}
		}
	default:
		return nil
	}
	if len(rels) == 0 {
		return nil
	}
	if len(rels) > maxArtifactCnt {
		return fmt.Errorf("%d result files (limit %d)", len(rels), maxArtifactCnt)
	}
	slices.Sort(rels)
	pw := &chunker{o: o}
	tw := tar.NewWriter(pw)
	var total int64
	for _, rel := range rels {
		full := filepath.Join(root, filepath.FromSlash(rel))
		// One open, then every judgement on the descriptor: a path swapped for
		// a symlink or a FIFO after it was listed is skipped, never read.
		f, fi, err := openArtifact(full)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) || notADir(err) {
				continue
			}
			return err
		}
		total = addSat(total, fi.Size())
		if total > maxArtifact {
			f.Close()
			return fmt.Errorf("results exceed %d bytes", int64(maxArtifact))
		}
		mode := int64(0o644)
		if fi.Mode()&0o111 != 0 {
			mode = 0o755
		}
		if err := tw.WriteHeader(&tar.Header{Name: rel, Mode: mode, Size: fi.Size(), Typeflag: tar.TypeReg}); err != nil {
			f.Close()
			return err
		}
		_, err = io.Copy(tw, io.LimitReader(artifactReader(f), fi.Size()))
		f.Close()
		if err != nil {
			return err
		}
	}
	if err := tw.Close(); err != nil {
		return err
	}
	if err := pw.flush(); err != nil {
		return err
	}
	return o.frame(wire.TArtifactEnd, nil)
}

// openArtifact opens a result file and artifactReader is what it is read
// through; variables so a test can make the open or the reads fail.
var openArtifact = openReadInfo

var artifactReader = func(f *os.File) io.Reader { return f }

// chunker turns a byte stream into artifact frames of at most chunk bytes.
type chunker struct {
	o   *out
	buf []byte
}

func (c *chunker) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		k := min(len(p), chunk-len(c.buf))
		c.buf = append(c.buf, p[:k]...)
		p = p[k:]
		if len(c.buf) == chunk {
			if err := c.flush(); err != nil {
				return 0, err
			}
		}
	}
	return n, nil
}

func (c *chunker) flush() error {
	if len(c.buf) == 0 {
		return nil
	}
	err := c.o.frame(wire.TArtifact, c.buf)
	c.buf = c.buf[:0]
	return err
}
