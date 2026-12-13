# offload

Run Go tests, fuzzing, benchmarks and builds on a shared remote x86 host
(`fractal`, a Ryzen 9 7950X), pinned to idle cores, so the workstation stays
free. The run happens there and so does the build: nothing falls back to
running locally.

```
GOBIN=~/.local/bin go install github.com/go-fleettools/offload/cmd/offload@v0.2.0
offload provision --host H --go 1.27.5   # a NEW host: Go SDK, git, gcc, data volume
offload setup            # installs the matching agent on the host (needs ~/sdk/go<ver> there)
offload status           # cores, load, what is running
```

## Provisioning a host

`offload provision --host ALIAS --go VERSION` brings a Debian/Ubuntu linux/amd64
host to what `setup` needs, over ssh with the alias's pinned host keys (never
disable `StrictHostKeyChecking`; `osvm hostkeys` pins a new server). Both flags
are required; there is no default host. It:

- installs `git`, `gcc`, `curl` and `ca-certificates` with `sudo -n apt-get`
  when `dpkg-query` does not report each as installed (status `i`, blank
  error flag; a held package counts as installed);
- installs `~/sdk/go<VERSION>`: the SHA-256 is read from
  `https://go.dev/dl/?mode=json` on this machine, the archive is downloaded
  on the host and a mismatch is refused (exit 77, nothing installed); an
  existing but broken `~/sdk/go<VERSION>` is refused, never deleted;
- mounts the data volume on `~/.cache`: only if `~/.cache` is empty and not
  already a mount point, and only if exactly one whole disk has no partition,
  no mount and no filesystem (it is formatted ext4, label `offload-cache`,
  after `blkid` is re-checked) or already carries ext4 `offload-cache` (then
  it is only mounted). A disk with any other filesystem is never touched.
  The volume is mounted by UUID, and an `/etc/fstab` line with
  `nosuid,nodev,nofail` makes the mount survive a reboot. The device is read
  before every decision and again right before `mkfs`; an unreadable device,
  an unlistable `~/.cache` or a second device carrying the label is refused.
  Caveat: data `blkid` cannot recognise (plain dm-crypt, a raw database
  device) looks blank to it, so check that the spare disk is really unused.

It is idempotent: a second run prints `nothing changed on HOST`. Every remote
argument is single-quoted; the fixed scripts take their values as positional
parameters, never by interpolation.

## Use

Flags of offload itself go before the Go arguments; everything after the first
flag that is not offload's belongs to `go`.

```
offload test -count=1 ./...
offload test --cores 8 --wait 10m -run TestX ./pkg
offload fuzz -run '^$' -fuzz FuzzX -fuzztime 5m ./pkg   # failing inputs come back to testdata/fuzz
offload bench --cores 1 -bench . -benchmem ./pkg         # one core, an idle physical core
offload build -o ./out/prog ./cmd/prog                   # linux/amd64 binary comes back
offload exec ./x.test -test.v                            # run a prebuilt linux/amd64 binary there
```

To keep the compile local and only run the test binary remotely, or to use the
agent from `go test` directly:

```
GOOS=linux GOARCH=amd64 go test -p 4 -exec "offload exec --wait 30m" ./...
```

Use `-p 4` or fewer with `-exec`: every test binary queues for its own cores.

Offload flags: `--host` (default `$OFFLOAD_HOST` or `fractal`), `--cores N`
(default 4; 1 for bench and exec), `--wait` (queue time for idle cores, default
2m), `--max-load X` (default 28), `--max-output-mb N` (default 64), `--avoid 9,13`,
`--go VERSION`, `--env NAME=VALUE`, `--pass NAME`, `--agent-binary PATH`, `-v`.

## How it chooses cores

The agent reads `/proc/stat` twice and `/proc/loadavg`, groups logical CPUs by
physical core (a core is idle only when both its hardware threads are), keeps
4 physical cores free, skips `--avoid` cores, takes a
non-blocking file lock per core so concurrent offload runs never share one,
and starts `go` under `taskset` on exactly those CPUs. When the host is over
`--max-load` or has no idle core it queues for `--wait`, then refuses.

## Exit status

`go`'s own status, or: 64 usage, 71 host unreachable, 72 host over its load
threshold or without idle cores, 73 all slots taken, 74 request refused, 75
protocol error, 76 output limit, 77 agent install failed.

## Security model

- The transport is `ssh` with `BatchMode`, no agent forwarding and no
  tty. The remote command line is fixed: it carries no user data. The request
  travels as length-prefixed frames on stdin, so nothing is ever interpolated
  into a remote shell.
- Only the files git lists (tracked, or untracked and not ignored) are sent,
  hash-addressed; paths are refused when absolute, empty, holding `.`, `..`,
  an empty component, a backslash or a control character, or when listed
  twice or under a reserved `.offload-*` directory. Modes are 644 or 755.
  Entry count, file size, total size and returned-result size are bounded;
  every decoder is fuzzed.
- Forwarded environment is a deny-list: any `NAME` (upper case, digits,
  underscore) is forwarded except these, which are refused. Exact names:
  `PATH`, `HOME`, `SHELL`, `USER`, `LOGNAME`, `TMPDIR`, `GOTMPDIR`, `PWD`,
  `GOROOT`, `GOPATH`, `GOCACHE`, `GOMODCACHE`, `GOENV`, `GOFLAGS`, `GOTOOLCHAIN`,
  `GOWORK`, `GOPROXY`, `GONOPROXY`, `GOSUMDB`, `GONOSUMDB`, `GONOSUMCHECK`,
  `GOINSECURE`, `GOPRIVATE`, `GOVCS`, `GOMAXPROCS`, `GOCACHEPROG`, `GOEXE`,
  `DATABASE_URL`, `DSN`.
  Prefixes: `LD_`, `DYLD_`, `SSH_`, `GH_`, `GITHUB_`, `GIT_`, `AWS_`, `AZURE_`,
  `GOOGLE_`, `OFFLOAD_`, `DOCKER_`, `KUBE`. Names containing `TOKEN`, `SECRET`,
  `PASSWORD`, `PASSWD`, `CREDENTIAL`, `PRIVATE`, `KEY`, `AUTH`, `COOKIE`,
  `SESSION` or `NETRC`. The host runs with `GOTOOLCHAIN=local`, its own
  module cache, and the checksum database on.
- Text that comes from the remote side and that the client prints itself
  (host ssh errors, install output, agent messages, new fuzz corpus names) has
  these characters dropped: ESC (U+001B), the other C0 control characters
  (U+0000 to U+001F, newline and tab excepted, so carriage return goes), DEL
  (U+007F) and the C1 control characters (U+0080 to U+009F). Nothing else is
  filtered: the text that followed an ESC (for example `[31m`) stays visible
  as plain characters, and bidirectional or invisible format characters pass.
  Newline and tab stay.
  The remote command's own stdout and stderr frames are passed through raw by
  design, like `ssh -T`: a hostile agent can therefore write any bytes to your
  terminal through them, so only use hosts you trust.
- Each run lives in its own directory under `~/.cache/offload`, removed at the
  end. A garbage collector, run when an agent starts, removes run directories
  older than 24 hours and unused blobs, and caps `runs/` at 8 GiB by evicting
  the oldest finished run directories first. A directory touched in the last
  hour is treated as a live run and is never evicted, so the cap can be
  exceeded while runs are live; growth inside one live run is not capped (it is
  that command's own output).
- `offload setup` building the agent on the host takes the agent's
  `install.lock` (needs `flock(1)` on the host); the cache trim skips while it
  is held, so it never cuts the module cache under an install.

## Behaviour notes (v0.2.0)

`build -o FILE` refuses to overwrite an existing file that is not executable.
`fuzz` skips corpus inputs that already exist locally and prints only the new
ones.

## Limits of v0.2.0

No `go.work`, no `replace` to a path outside the repository, no symlinks, no
`-coverprofile` or absolute local paths in arguments, no ssh connection
multiplexing, linux/amd64 hosts only.

## Development

`go test ./...` uses an in-process agent and a fake transport; the test against
the real host runs when `ssh fractal true` works (set `OFFLOAD_TEST_HOST` to
use another).
