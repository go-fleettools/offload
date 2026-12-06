# offload

Run Go tests, fuzzing, benchmarks and builds on a shared remote x86 host
(`fractal`, a Ryzen 9 7950X), pinned to idle cores, so the workstation stays
free. The run happens there and so does the build: nothing falls back to
running locally.

```
GOBIN=~/.local/bin go install github.com/go-fleettools/offload/cmd/offload@v0.2.2
offload setup            # installs the matching agent on the host (needs ~/sdk/go<ver> there)
offload status           # cores, load, what is running
```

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
protocol error, 76 output or run-directory limit, 77 agent install failed.
A `go` status outside 1..255 (the remote agent chooses it, and 0 would hide a
failure) is reported as 75.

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
  `DATABASE_URL`, `DSN`, `HTTP_PROXY`, `HTTPS_PROXY`, `ALL_PROXY`, `NO_PROXY`,
  `FTP_PROXY`. Proxies are refused because a proxy URL can embed credentials
  (userinfo before the host) that would then be sent to the host, and because
  it names the workstation's network, not the host's. Any name containing
  `PROXY` is refused, and so is any value, under any name, that carries a URL
  whose userinfo has a password (a colon, or its `%3A` form, between the user
  and the `@`). A login alone is refused too, since on `https` and the like it
  is a token; only the account schemes `ssh`, `sftp`, `git+ssh`, `ssh+git` and
  `svn+ssh` accept one (`ssh://git@host`). This is a heuristic, not a secret
  scanner: a scheme-relative `//login@host`, or a URL hidden in another
  shape, is not recognised, and
  a credential in another shape (a `MYSQL_DSN`-style `user:pass@tcp(host)`
  value, a bare token) is not recognised, so keep secrets out of what you
  forward. Your own proxy variables never reach `go` on the host: the agent
  builds the run's environment from scratch. Lower-case names (`http_proxy`)
  are refused too: only upper case, digits and underscore are NAME-shaped.
  Prefixes: `LD_`, `DYLD_`, `SSH_`, `GH_`, `GITHUB_`, `GIT_`, `AWS_`, `AZURE_`,
  `GOOGLE_`, `OFFLOAD_`, `DOCKER_`, `KUBE`. Names containing `TOKEN`, `SECRET`,
  `PASSWORD`, `PASSWD`, `CREDENTIAL`, `PRIVATE`, `KEY`, `AUTH`, `COOKIE`,
  `SESSION`, `NETRC` or `PROXY`. The host runs with `GOTOOLCHAIN=local`, its own
  module cache, and the checksum database on.
- Text that comes from the remote side and that the client prints itself
  (host ssh errors, install output, agent messages, new fuzz corpus names) has
  these characters dropped: ESC (U+001B), the other C0 control characters
  (U+0000 to U+001F, newline and tab excepted, so carriage return goes), DEL
  (U+007F) and the C1 control characters (U+0080 to U+009F). Nothing else is
  filtered: the text that followed an ESC (for example `[31m`) stays visible
  as plain characters, and bidirectional or invisible format characters pass.
  Invalid UTF-8 bytes become U+FFFD. Newline and tab stay.
  The remote command's own stdout and stderr frames are passed through raw by
  design, like `ssh -T`: a hostile agent can therefore write any bytes to your
  terminal through them, so only use hosts you trust.
- Each run lives in its own directory under `~/.cache/offload`, removed at the
  end. A garbage collector, run when an agent starts but at most once an hour
  (`gc.stamp`), removes run directories older than 24 hours and unused blobs,
  and caps `runs/` at 8 GiB by evicting the oldest finished run directories
  first.
- Every run holds an exclusive lock on `.run.lock` in its directory for its
  whole life. The collector never evicts a run whose lock is held, however old
  or quiet its directory is, so the cap can be exceeded while runs are live.
  A free lock file younger than one minute also counts as live (a run that is
  just starting). The mtime rule (a directory touched in the last hour is a
  live run) is only the fallback, for a directory with no lock file (a run of
  an older agent) or whose lock cannot be taken. A `.run.lock` that is a
  symlink, a FIFO or any non-regular file, or a regular file with more than one
  hard link, is not a lock either, and falls back to the mtime rule. Every
  lock, directory and artifact the agent opens goes through one function that
  opens without following a symlink in the last path component, without
  blocking on a FIFO, and judges the open descriptor (kind, link count, and for
  the locks the owner); a type-checked test (go/types, any import alias or
  method value) fails on a call or reference to os, io/ioutil, io/fs,
  path/filepath, syscall or x/sys/unix functions that open, read or walk a
  path outside that function. It does not cover stat, rename, remove, mkdir or
  chmod. Reads of `gc.stamp`, topology files and directory walks use the same
  function. This is Unix only: the Windows build has no such checks (a stub),
  and CI only vets it. The same applies to the install lock and the cache
  trim: a trim skips while `install.lock` is a symlink, a FIFO, a directory,
  hard-linked or owned by another user.
- One run directory is capped too, softly: the agent checks its size every 5
  seconds, and a run whose directory passes 4 GiB (half the `runs/` cap) is
  stopped with exit status 76 and the message `the run directory grew past N
  bytes; the run was stopped`. A run can overshoot the cap by what it writes
  between two checks (about 10 seconds with the walk itself). Sizes are disk
  blocks (directories included), a hard-linked file counts once, and a tree of
  more than four million entries, or 128 or more nested directory levels,
  counts as over any cap, and so does an entry the system cannot measure (a
  path longer than it accepts). A directory removed during the walk counts
  nothing, and a directory is opened without following a symlink in its last
  path component and without blocking on a FIFO swapped in for it. Limit: a
  symlink swapped in for a parent directory while the walk is under way is
  followed (the walk is a size estimate for the cap, not a security boundary);
  another limit: a directory whose listing fails midway (EIO) counts what was
  listed, not the rest; another limit: a directory the walk may not
  list (a run that chmods a subdirectory to 000), or may list but not search
  (0400), is counted by its own blocks only, so a run can hide files from the
  run-directory cap that way. The agent writes a line for it on its own stderr
  on the host; the client shows the agent's stderr only when the agent fails
  to start, so in a normal run that line stays on the host. The walk reads each
  directory in batches, so its memory does not grow with the tree, and the sums
  saturate rather than wrap. After an agent crash, processes the run
  started in their own process groups may survive it.
- Installing the agent on the host by building it (`offload setup`, and the
  automatic install on the first command that finds no agent) takes the
  agent's `install.lock` (needs `flock(1)` on the host; the install is refused
  without it). It waits at most 600 seconds; if the lock is still held the
  script prints `could not take the agent's install lock` and exits 1, never
  installing unlocked. The cache trim skips silently while the lock is held
  and tries again at the next collection (at most an hour later), so it never
  cuts the module cache under an install. Uploading a binary with
  `--agent-binary` does not use the lock. The install script creates the lock
  directory (mode 0700) and the lock file (0600, with noclobber, so an existing
  file is never truncated) only when they are absent, whatever the host's
  umask, and repairs nothing: it never renames, truncates, chmods or removes an
  existing path. It refuses (exit 1, the path named, "remove it by hand")
  unless the directory is a real directory of mode 0700 owned by the user and
  the lock a regular file with one hard link owned by the user (tested with
  POSIX `find -prune -type -perm -user -links`); a symlink, a FIFO, a
  directory, a hard link, another user's file or a wrong mode is refused, and
  so is any of `id`, `find`, `flock` or the open failing. A host whose
  `flock(1)` has no `-w` (BusyBox, so Alpine) is refused with a message saying
  so, not run unlocked. A failure of the lock setup stops the script before
  `go install` runs.

## Behaviour notes (v0.2.2)

`build -o FILE` refuses to overwrite an existing file that is not executable.
`fuzz` skips corpus inputs that already exist locally and prints only the new
ones.

## Limits of v0.2.2

A development build (a version that is not a clean tag, such as `(devel)` or
`+dirty`) refuses every command, not only the install, unless `--agent-binary`
is given: install a tagged release instead.

No `go.work`, no `replace` to a path outside the repository, no symlinks, no
`-coverprofile` or absolute local paths in arguments, no ssh connection
multiplexing, linux/amd64 hosts only.

## Development

`go test ./...` uses an in-process agent and a fake transport; the test against
the real host runs when `ssh fractal true` works (set `OFFLOAD_TEST_HOST` to
use another).
