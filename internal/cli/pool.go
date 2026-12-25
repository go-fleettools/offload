package cli

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-fleettools/offload/internal/client"
	"github.com/go-fleettools/offload/internal/tree"
	"github.com/go-fleettools/offload/internal/wire"
	"github.com/go-hamadryad/hamadryad/cobra"
)

// DefaultHosts is the pool a run picks its host from when neither --host nor
// OFFLOAD_HOST names one. The HostsFile replaces it.
var DefaultHosts = []string{
	"offload-ccdps", "offload-ccdps-2", "offload-ccdps-4", "offload-ccdps-6",
	"offload-ccdps-7", "offload-ccdps-8", "offload-ccdps-9", "offload-ccdps-10",
}

// HostsFile is the name, in <user config dir>/offload, of the file that
// replaces DefaultHosts: one host per line, # comments.
const HostsFile = "hosts"

const (
	maxHostsBytes = 64 << 10
	maxHosts      = 32
	// loadMargin is how far above the least loaded host another still counts as
	// equal to it, so that the runs of one module keep the same warm caches.
	loadMargin = 8
)

var (
	// probeLimit bounds one probe; ssh's own ConnectTimeout is 10 s.
	probeLimit = 12 * time.Second
	// probeGrace is how much longer the other hosts get once one that can start
	// the run has answered, so that a powered-off VM does not delay every run.
	probeGrace = 3 * time.Second
	// statusLimit bounds the status of one host of the pool.
	statusLimit = 30 * time.Second
)

// probeAll probes every host, cutting off the late ones probeGrace after the
// first answer that can start the run.
func probeAll(ctx context.Context, ms []*member, o *Options, cores int) {
	type answer struct {
		i int
		m member
	}
	answers := make(chan answer, len(ms))
	stop := make([]context.CancelFunc, len(ms))
	for i, m := range ms {
		var mctx context.Context
		// Cancelled only when late: cancelling also kills the ssh of a host that
		// has answered and is trimming its cache.
		mctx, stop[i] = context.WithCancel(ctx)
		go func(i int, m member) {
			m.probe(mctx)
			answers <- answer{i, m}
		}(i, *m)
	}
	done := make([]bool, len(ms))
	var late <-chan time.Time
	for range ms {
		select {
		case a := <-answers:
			*ms[a.i], done[a.i] = a.m, true
			if late == nil && a.m.err == nil && !a.m.unknown() && a.m.eligible(o, cores) {
				late = time.After(probeGrace)
			}
			continue
		case <-late:
		}
		break
	}
	for i, m := range ms {
		if !done[i] {
			stop[i]()
			m.err = fmt.Errorf("no answer %v after the first usable host", probeGrace)
		}
	}
}

// pooled reports whether no host was named, so the pool is used.
func pooled(o *Options, getenv func(string) string) bool {
	return !o.Set["host"] && getenv("OFFLOAD_HOST") == ""
}

// poolHosts is the content of the HostsFile, or DefaultHosts when there is no
// such file. A file that is there and cannot be used is an error, never a
// silent return to the default.
func poolHosts(d Deps) ([]string, error) {
	cfg := d.ConfigDir
	if cfg == nil {
		cfg = os.UserConfigDir
	}
	base, err := cfg()
	if err != nil {
		return nil, fail(wire.CodeUsage, "no config directory: %v", err)
	}
	name := filepath.Join(base, "offload", HostsFile)
	// Stat before open: opening a FIFO would block.
	fi, err := statPath(name)
	if errors.Is(err, os.ErrNotExist) {
		return DefaultHosts, nil
	}
	if err == nil && !fi.Mode().IsRegular() {
		err = errors.New("not a regular file")
	}
	if err == nil {
		err = notWritableByOthers(fi)
	}
	if err != nil {
		return nil, fail(wire.CodeUsage, "%s: %v", name, err)
	}
	f, err := openFile(name)
	if err != nil {
		return nil, fail(wire.CodeUsage, "%v", err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxHostsBytes+1))
	if err != nil {
		return nil, fail(wire.CodeUsage, "%s: %v", name, err)
	}
	if len(data) > maxHostsBytes {
		return nil, fail(wire.CodeUsage, "%s is larger than %d bytes", name, maxHostsBytes)
	}
	var hosts []string
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || slices.Contains(hosts, line) {
			continue
		}
		if !client.ValidHost(line) {
			return nil, fail(wire.CodeUsage, "%s: %q is not a plain host name", name, line)
		}
		hosts = append(hosts, line)
	}
	if len(hosts) == 0 || len(hosts) > maxHosts {
		return nil, fail(wire.CodeUsage, "%s must name 1 to %d hosts, it names %d", name, maxHosts, len(hosts))
	}
	return hosts, nil
}

// member is one host of the pool as the probe found it.
type member struct {
	host string
	o    Options // o with Host set
	tr   client.Transport
	p    *wire.Probe // nil = the agent of this version is not installed
	err  error       // set = skipped
}

func (m *member) probe(ctx context.Context) {
	p, err := client.Probe(ctx, m.tr, m.o.Go, minFreeBytes(m.o.MinFreeGB), probeLimit)
	var te *client.TransportError
	switch {
	case errors.As(err, &te) && errors.Is(te.Kind, client.ErrNotInstalled):
		m.p = nil
	case err != nil:
		m.err = err
	default:
		m.p = p
	}
}

// unknown reports whether an install has to come before this host can be judged.
func (m *member) unknown() bool { return m.p == nil || !m.p.Go }

func (m *member) load() float64 { return max(m.p.Load1, float64(m.p.Held)) }

func (m *member) disk(o *Options) bool {
	floor := minFreeBytes(o.MinFreeGB)
	return floor < 0 || m.p.Free < 0 || m.p.Free >= floor
}

func (m *member) capacity(cores int) bool { return cores <= m.p.Cores-m.p.Reserve }

func (m *member) eligible(o *Options, cores int) bool {
	return m.p.Load1 <= o.MaxLoad && m.disk(o) && m.p.Held+cores <= m.p.Cores-m.p.Reserve && m.p.Idle >= cores
}

// weight ranks host for key (rendezvous hashing).
func weight(key, host string) uint64 {
	sum := sha256.Sum256([]byte(key + "\x00" + host))
	return binary.BigEndian.Uint64(sum[:8])
}

// choose picks the host for a run of cores cores, or nil when none answered.
// Among the hosts that can start it at once, it takes, of those within
// loadMargin of the least loaded, the first in the order key gives. A host that
// still needs the agent (an install can take minutes) competes only when there
// is no such host or all of them are loaded. When none can start it, the agent
// of the best of the others queues the run or refuses it with its own exit
// status.
func choose(ms []*member, o *Options, cores int, key string) *member {
	var ready, unknown, known []*member
	for _, m := range ms {
		switch {
		case m.err != nil:
		case m.unknown():
			unknown = append(unknown, m)
		default:
			known = append(known, m)
			if m.eligible(o, cores) {
				ready = append(ready, m)
			}
		}
	}
	if len(ready) > 0 || len(unknown) > 0 {
		var least float64
		if len(ready) > 0 {
			least = slices.MinFunc(ready, func(a, b *member) int { return cmp.Compare(a.load(), b.load()) }).load()
		}
		var cands []*member
		if len(ready) == 0 || least > loadMargin {
			cands = unknown
		}
		for _, m := range ready {
			if m.load() <= least+loadMargin {
				cands = append(cands, m)
			}
		}
		return slices.MaxFunc(cands, func(a, b *member) int { return cmp.Compare(weight(key, a.host), weight(key, b.host)) })
	}
	if len(known) == 0 {
		return nil
	}
	rank := func(m *member) int {
		switch {
		case !m.capacity(cores):
			return 2
		case !m.disk(o):
			return 1
		}
		return 0
	}
	return slices.MinFunc(known, func(a, b *member) int {
		if c := cmp.Compare(rank(a), rank(b)); c != 0 {
			return c
		}
		if rank(a) == 1 {
			return cmp.Compare(b.p.Free, a.p.Free)
		}
		// A host whose admission lock is held has no core count: its load alone
		// would put it first, and a run queued there can time out.
		if a.p.Locked != b.p.Locked {
			if a.p.Locked {
				return 1
			}
			return -1
		}
		return cmp.Compare(a.load(), b.load())
	})
}

// poolKey names the work, so that the same work goes back to the same host: the
// module path of dir's go.mod (copies and worktrees share it), else dir.
func poolKey(dir string) string {
	root, err := tree.FindModuleRoot(dir)
	if err != nil {
		return dir
	}
	f, err := openFile(filepath.Join(root, "go.mod"))
	if err != nil {
		return dir
	}
	defer f.Close()
	sc := bufio.NewScanner(io.LimitReader(f, maxHostsBytes))
	for sc.Scan() {
		line, _, _ := strings.Cut(sc.Text(), "//") // no module path holds "//"
		if w := strings.Fields(line); len(w) == 2 && w[0] == "module" {
			return w[1]
		}
	}
	return dir
}

func (d Deps) members(o *Options, stderr io.Writer) ([]*member, error) {
	hosts, err := poolHosts(d)
	if err != nil {
		return nil, err
	}
	ms := make([]*member, len(hosts))
	for i, h := range hosts {
		m := &member{host: h, o: *o}
		m.o.Host = h
		if m.tr, err = d.transport(&m.o, stderr); err != nil {
			return nil, err
		}
		ms[i] = m
	}
	return ms, nil
}

func each(ms []*member, f func(int, *member)) {
	var wg sync.WaitGroup
	for i, m := range ms {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f(i, m)
		}()
	}
	wg.Wait()
}

// target is the transport of the run: of the host named, or of the one picked
// from the pool, which o.Host then names. say prints the pick without -v.
func (d Deps) target(ctx context.Context, o *Options, stderr io.Writer, cores int, dir string, say bool) (client.Transport, error) {
	if !pooled(o, d.Getenv) {
		return d.transport(o, stderr)
	}
	if len(o.Avoid) > 0 {
		return nil, fail(wire.CodeUsage, "--avoid numbers the cores of one host: name it with --host")
	}
	ms, err := d.members(o, stderr)
	if err != nil {
		return nil, err
	}
	probeAll(ctx, ms, o, cores)
	if o.Verbose {
		for _, m := range ms {
			if m.err != nil {
				fmt.Fprintf(stderr, "offload: skipping %s: %v\n", m.host, m.err)
			}
		}
	}
	key := poolKey(dir)
	var setup error
	var m *member
	// A host is installed once at most, so this many turns reach the pick.
	for range len(ms) + 1 {
		m = choose(ms, o, cores, key)
		if m == nil || !m.unknown() {
			break
		}
		fmt.Fprintln(stderr, "offload: installing the agent on", m.host)
		if err := installOn(ctx, m.tr, o); err != nil {
			setup, m.err = err, err
			fmt.Fprintf(stderr, "offload: skipping %s: %v\n", m.host, err)
			continue
		}
		m.probe(ctx)
		if m.err == nil && m.unknown() { // never install the same host twice
			m.err = errors.New("the agent or the toolchain is still missing after the install")
			setup = fail(wire.CodeSetup, "%s: %v", m.host, m.err)
		}
	}
	if m == nil || m.unknown() {
		if setup != nil {
			return nil, setup
		}
		var why []string
		for _, m := range ms {
			why = append(why, fmt.Sprintf("%s: %v", m.host, m.err))
		}
		return nil, fail(wire.CodeUnreachable, "no host of the pool answered\n  %s", strings.Join(why, "\n  "))
	}
	o.Host = m.host
	if say || o.Verbose {
		fmt.Fprintf(stderr, "offload: using %s (load %.2f, %d idle cores, %.1f GiB free)\n",
			m.host, m.p.Load1, m.p.Idle, float64(m.p.Free)/(1<<30))
	}
	return m.tr, nil
}

// installOn installs the agent of this version over tr.
func installOn(ctx context.Context, tr client.Transport, o *Options) error {
	in, ok := tr.(installer)
	if !ok {
		return fail(wire.CodeUsage, "this transport cannot install the agent")
	}
	if err := in.Install(ctx, o.Go, o.AgentBinary); err != nil {
		return asExit(err)
	}
	return nil
}

// statusAll shows every host of the pool.
func statusAll(cmd *cobra.Command, d Deps, o *Options, req client.Request) error {
	ms, err := d.members(o, cmd.ErrOrStderr())
	if err != nil {
		return err
	}
	out := make([]bytes.Buffer, len(ms))
	errs := make([]bytes.Buffer, len(ms))
	each(ms, func(i int, m *member) {
		c := &cobra.Command{}
		parent := cmd.Context()
		if parent == nil {
			parent = context.Background()
		}
		c.SetContext(parent)
		c.SetErr(&errs[i])
		r := req
		r.Stdout, r.Stderr = &out[i], &errs[i]
		m.err = runLimited(c, m.tr, &m.o, r, statusLimit)
	})
	answered := 0
	var first error
	for i, m := range ms {
		fmt.Fprintf(cmd.OutOrStdout(), "== %s ==\n", m.host)
		_, _ = cmd.OutOrStdout().Write(out[i].Bytes())
		_, _ = cmd.ErrOrStderr().Write(errs[i].Bytes())
		if m.err == nil {
			answered++
			continue
		}
		fmt.Fprintf(cmd.OutOrStdout(), "unavailable: %v\n", m.err)
		if first == nil {
			first = m.err
		}
	}
	if answered > 0 {
		return nil
	}
	var ee *ExitError
	if errors.As(first, &ee) {
		return fail(ee.Code, "no host of the pool answered: %s", ee.Msg)
	}
	return first
}

// setupAll installs the agent on every host of the pool.
func setupAll(cmd *cobra.Command, d Deps, o *Options) error {
	ms, err := d.members(o, cmd.ErrOrStderr())
	if err != nil {
		return err
	}
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	each(ms, func(_ int, m *member) { m.err = installOn(ctx, m.tr, o) })
	var failed []string
	code := 0
	for _, m := range ms {
		if m.err == nil {
			fmt.Fprintln(cmd.OutOrStdout(), "offload: agent installed on", m.host)
			continue
		}
		var ee *ExitError
		if errors.As(m.err, &ee) && code == 0 {
			code = ee.Code
		}
		failed = append(failed, m.host+": "+m.err.Error())
	}
	if len(failed) > 0 {
		return fail(code, "setup failed on %d of %d hosts\n  %s", len(failed), len(ms), strings.Join(failed, "\n  "))
	}
	return nil
}
