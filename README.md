# offload

Run Go tests, fuzzing, benchmarks and builds on a shared remote x86 host,
picked from a pool, pinned to idle cores, so the workstation stays free. The
run happens there and so does the build: nothing falls back to running
locally.

```
GOBIN=~/.local/bin go install github.com/go-fleettools/offload/cmd/offload@latest
offload setup            # installs the matching agent on every host of the pool (fetches ~/sdk/go<ver> through the host's go 1.21+ if absent)
offload status           # cores, load, free disk, what is running, per host
```

## Which host

`--host NAME`, else `$OFFLOAD_HOST`, names the host, any `ssh` destination
(`offload test --host fractal ./...`). With neither, offload picks one from the
pool: `offload-ccdps`, `offload-ccdps-2`, `-4`, `-6`, `-7`, `-8`, `-9` and `-10`
(`ssh` aliases from `~/.ssh/config`). A file replaces that list, one host per
line, `#` comments, at most 32: `<os.UserConfigDir()>/offload/hosts`
(`~/Library/Application Support/offload/hosts` on macOS,
`~/.config/offload/hosts` on Linux). A file rather than a variable, so that
every session, hook and `mutsweep` reads the same pool. A file that is there
but unusable (empty, a bad name, writable by others) exits 64.

Every member is probed at once. Among those with `--cores` idle cores, load
under `--max-load` and free disk over `--min-free-gb`, offload takes one whose
load is close to the lowest, and the same one for the same module (the `go.mod`
module path), so its caches stay warm. A member without the agent is installed
when it is picked. A member that does not answer is skipped (named with `-v`);
when none answers the exit is 71. When none can start the run at once, one is
still chosen, and its agent queues or refuses it as usual (72, 73, 74, 80).
There is no second attempt on another host after a refusal.

`status` and `setup` act on every member. `--avoid` and `startbench --pmu-sudo`
refer to one machine's cores and sudo rules, and need the host named (64
otherwise). `bench` and `startbench` print the host they picked; the others do
with `-v`.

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

Offload flags: `--host` (default `$OFFLOAD_HOST`, else [the pool](#which-host)), `--cores N`
(default 4; 1 for bench and exec), `--wait` (queue time for idle cores, default
2m), `--max-load X` (default 28), `--max-output-mb N` (default 64), `--avoid 9,13`,
`--min-free-gb X` (default 5; 0 switches the check off), `--go VERSION`,
`--env NAME=VALUE`, `--pass NAME`, `--agent-binary PATH`, [`--with-git`](#a-test-that-asks-git-about-the-checkout-with-git), `-v`.

## A test that asks git about the checkout: `--with-git`

The tree offload ships is what `git ls-files` names, so `.git` itself never
travels: git does not list it. A test that asks git which files the checkout
**tracks** — a repository-hygiene test, say, checking that no generated file is
committed — therefore reads `fatal: not a git repository` on the host and fails
there while passing at home. That is a false red, and a false red about the
repository's own rules is the worst kind: it trains you to ignore the lane.

`--with-git` ships the smallest thing that answers the question:

```
offload test --with-git -run TestNoGeneratedFileIsCommitted ./internal/repo
```

What travels is the real `.git/index` — the staging area, which is where git
keeps the list of tracked paths — an unborn `.git/HEAD`, and an empty
placeholder in `.git/objects/` and `.git/refs/` so that git accepts the
directory at all. Nothing else:

- **No object and no ref**, so no history reaches the host. `git ls-files`,
  `git ls-files --error-unmatch PATH` and `git check-ignore` answer exactly as
  they do at home, but `git rev-parse HEAD` **fails** (the branch is unborn),
  `git log` finds nothing, and `git status` reads every tracked file as *added*,
  because it compares the index against an empty HEAD.
- **No `.git/config`**, which can carry remote URLs, `insteadOf` rewrites and
  credential helpers. The measurement says git does not need it for any of the
  above, so it stays home.
- `HEAD` points at `refs/heads/offload-no-history`, a name no repository of
  yours uses: a run that writes to it cannot be mistaken for work on a branch.

The index travels as bytes read and hashed when the manifest was built, not as
a path read again at send time: git rewrites its index whenever it refreshes a
stat, and a second read would be a different file, which the client would
rightly report as *changed while it was being sent*.

Rebuilding a repository on the host instead (`git init && git add -A`) was
rejected on purpose: it would make the files offload ships but git does **not**
track read as tracked, turning the very distinction the test measures into a
false green.

`--with-git` is refused with `--delegate` (which runs in this checkout, `.git`
and all) and on `status` (which ships no tree); both would otherwise be dropped
without a word.

## Hook: keep heavy runs off the workstation

`offload hook` is a Claude Code `PreToolUse` hook for the `Bash` tool. It reads
the hook event on stdin and refuses, naming the `offload` command to run
instead:

- a whole test suite (`go test` or `gotest` without `-run`) → `offload test`;
- a benchmark (`-bench` other than `^$`) → `offload bench`;
- a fuzz run (`-fuzz`) → `offload fuzz`;
- `mutsweep` without an `offload` runner after `--` →
  `mutsweep ... -unread-exit 71-77,80 -- offload test -failfast ./...`
  (`mutsweep -tally` runs nothing and is allowed).

`-h`, `-c`, `-list`, `-exec offload …` and a non-empty `-run` selection stay
local (`-run ''` selects every test, so it is a whole suite). The command is
split on `;`, `&`, `|`, parentheses and newlines; leading `NAME=value`, the
shell's reserved words (`if`, `then`, `do`, `!`, `{` …), `env` (with `-u`,
`-C`, `-S`), `time`, `nohup`, `nice`, `timeout`, `command`, `exec`,
`caffeinate`, `sudo`, `xargs`, `stdbuf`, `arch` and `taskpolicy` (with their
options' values) are looked through; the string of `sh -c` / `bash -c` (after options such as
`-o pipefail`, `-O extglob`, `+x`, `--norc`) and the words of `eval` are
judged as command lines of their own. Comments are skipped, and arithmetic
(`$(( ))`, `(( ))`) is one word, so its `<<` is a shift; `((cd x && …) )` is
two subshells, as in bash, and its commands are judged. A redirection
(`2>&1`, `> log`, `&> log`), wherever it stands, is not a word of its command,
so it is neither judged nor repeated in the suggestion; an unquoted `$(…)`
in its target is judged. A here-document's
body is input, not commands, and is skipped, unless a shell on its line reads
commands from standard input (`bash <<'EOF'`, `cat <<EOF | sh`): then the body
is judged too. Not visible to the hook: a command assembled at run time
(`sh -c "$x"`, a script file), a command substitution in double quotes
(`"$(…)"`) or backticks, a shell fed by a here-string (`bash <<<'…'`), and what
follows a target that holds a `$(…)` with more text after it
(`> $(date).log go test ./...`, `go > $(date +%s) test ./...`). Where bash and
zsh read a line differently (`timeout 30>log …`, `2&>log`), it is judged as
each would run it. The string of a nested `bash -c`, `zsh -c`, `dash -c` or
`ksh -c` is read as that shell would, and `sh -c` as bash; a here-document
that feeds a shell is read as every one of them would. An event it cannot read
is allowed:
a refusal is a verdict, not a failure mode.

```json
{"hooks": {"PreToolUse": [
  {"matcher": "Bash", "hooks": [{"type": "command", "command": "offload hook"}]}
]}}
```

A module whose tests must run locally (they drive macOS, a GPU, a display)
commits a non-empty `.offload-local` at its root; its first line is the
reason. It counts only once committed, and only while the working copy holds
the committed content: a waiver written on the spot by the session it would
excuse is refused until it has been through review. The waiver covers that
module only: a nested module with its own `go.mod` does not inherit it. It is
looked up from the session's working directory (the event's `cwd`), not from
a `cd` or `go -C` inside the command.

## Cross-target code: `offload test --delegate`

The host runs linux/amd64. Code for another target (tamago/arm64 under QEMU, a
board) cannot run there, and `mutsweep` must still be given `offload` as its
runner for the hook to allow it. `--delegate PATH` keeps that contract:

    mutsweep ... -unread-exit 71-77,80,81 -- offload test --delegate /abs/qemutest -root . ./pkg

`offload test --delegate PATH [args]` runs PATH **on this machine**, in the
current directory, with `args` as its own arguments, and reads its status as
`go test`'s: 0 every test passed, 1 at least one failed, anything else (another
status, a signal, a program that cannot start) is **no verdict** and exits 81.
`mutsweep` reads any status but its `-caught-exit` (1) as UNREAD, so a crashed
runner is never a caught mutant. `offload hook` needs no change: the sweep's
runner is still `offload test`.

PATH must be absolute and listed, one absolute path per line (`#` comments), in
`<os.UserConfigDir()>/offload/delegates` (`~/Library/Application Support/offload/delegates`
on macOS, `~/.config/offload/delegates` on Linux). The file is read from the
user's own configuration and there is no environment override, so a command
line cannot name its own delegate. PATH and the list are resolved through
symlinks; a delegate or a list that the group or the world can write is
refused (74), as is a program that is not listed. The child gets
`OFFLOAD_DELEGATE=<resolved path>` in its environment. Signing the delegates is
left for later. `--delegate` is for `test` only.

Delegate binaries MUST live in directories not writable by other users. The
list of delegates validates the file permissions, not the parent directory.

`--delegate` runs on this machine, so offload's own host flags (`--host`,
`--cores`, `--wait`, `--max-load`, `--max-output-mb`, `--min-free-gb`,
`--avoid`, `--go`, `--env`, `--pass`, `--agent-binary`) are refused with it
(usage, 64) rather than dropped without a word. Give the delegate its own flags
after its path.

## Start-up benchmark

`offload startbench` measures the start-up wall time of several linux/amd64
programs, interleaved on one exclusive core of an offload host. POSIX hosts
only; refused on Windows.

```sh
offload startbench --aa old,twin --baseline old \
    --file sample.png --stdin /dev/null --rounds 200 --warmup 5 \
    old="./tool-old --version" new="./tool-new --version" twin="./tool-old --version"
```

Each `label="path args..."` is shipped once per distinct file (the ELF type is
checked locally). On the host the driver thread is pinned to one CPU of the
lease (its SMT sibling is in the lease but neither pinned nor checked idle),
sets `GOMAXPROCS=1`, checks the load, runs `--warmup`
rounds then `--rounds` rounds in a shuffled order (the seed is printed;
`--seed` replays it) and prints a markdown table: median, p10 and p90 in
microseconds, delta against `--baseline` and a verdict. `--file` fixtures are
placed in each program's working directory; `--stdin` defaults to /dev/null.

`--copies N` (default 3, at least 1, at most 64, and variants x copies at most
256 files; above that the command refuses with a usage error, since every copy
is a full copy of a program on the host's disk) runs each distinct program as N
byte-identical copies under distinct names on the host (the host makes them
from the shipped file, checks each sha256, and removes them afterwards), each
interleaved as its own label `label#1..#N`. A file's place in the page cache
biases its start-up, which one file per variant cannot see; the copies of one
variant are A/A twins, so that bias lands in the floor. The host creates the
copies in an order shuffled from the run's seed over every (variant, copy) pair
(a fixed order, baseline first, measured a bias with creation rank), and each
report lists it as `copy creation order (rank=label, ...)`, so a reader can
check the medians against rank. Copy k of a variant is
compared with copy k of the baseline: the report has a row per copy and a
"Verdict per variant" table (a copy's own row says "this copy only: faster",
"slower" or "below floor", never the bare word: only the per-variant table is
quotable), and a variant is faster or slower only when ALL
its copies agree in sign and each clears the floor, otherwise "not measurable".
`--runs R` (default 1, at least 1) repeats the whole interleaved measurement R
times, with fresh copies and a new seed each time (run 1 uses `--seed`, so a
single run replays), and ends with a combined verdict: faster or slower only if
every run agrees. Counters (`perf stat`) are read in the last run only. The
combined line reads
`combined vs BASE over R runs: V faster (R/R runs agree), W not measurable (runs disagree)`.

An A/A control is mandatory: two labels must run the same sha256 AND the same
argument vector, or be declared with `--aa a,b`; with `--copies 2` or more the
copies are that control. Without one (`--copies 1`) the command exits 78
before contacting the host. The A/A floor is the 95th percentile of the median difference of
1000 seeded bootstrap draws from the pair's pooled rounds, never below the
twins' observed gap (the method is printed in the report header); a delta no
larger than it is "not measurable", never a gain. A label whose commands exit
non-zero gets no verdict. A second table, after the timing table, gives the
child's resource usage taken from `wait4` (no PMU or perf needed): the median
over the timed rounds of minor faults (`minflt`), major faults (`majflt`),
voluntary and involuntary context switches (`nvcsw`, `nivcsw`), each with its
difference from `--baseline`. These are counts, not times. `maxrss` is not
reported: Go starts the child with vfork semantics, so wait4's `ru_maxrss`
inherits the driver's peak and is not the child's. The usage is read after the timed window closes, so it adds
nothing to it; a field that cannot be read (non-Linux host, or a missing
round) prints `n/a`, never a zero. It is the way to attribute a start-up gap
to page faults when the host has no PMU. `perf stat` counters (cycles:u, cycles:k,
page-faults, instructions:u) are added when the host has a PMU; otherwise the
report says "PMU unavailable" and keeps the wall table. Exit 79: the load at
the end exceeded `--max-load`, the table is marked INVALID.

On a host whose `kernel.perf_event_paranoid` forbids an unprivileged `perf stat`
(3 on Debian 13; the setting is left alone), `--pmu-sudo` reads the counters
through one small root-owned wrapper, `offload-perfstat`
(`cmd/offload-perfstat`), run as `sudo -n /usr/local/libexec/offload-perfstat --
PROGRAM [ARGS…]` (`--pmu-wrapper` names another absolute path). The wrapper is the
ONLY program sudoers lets through. It runs `/usr/bin/perf stat` with a fixed event
list (cycles:u, cycles:k, page-faults, instructions:u), no `-o` (perf writes the
counters to a pipe, `--log-fd`, and the wrapper prints them on its standard
output), and no perf option chosen by the caller. The measured program is dropped
to `SUDO_UID`/`SUDO_GID` (refused when missing, not a number, or 0) by a second
stage of the wrapper that first closes every descriptor above 2 and then runs
`setpriv --reuid --regid --init-groups --inh-caps=-all --bounding-set=-all
--no-new-privs`, then `env -i GOMAXPROCS=1 PATH=… PROGRAM`; the caller's
environment is never passed on. A program name containing `=` is refused (`env`
would take it for an assignment even after `--`).

Install it by hand, as root (offload installs only the user's agent, never a
root file):

```sh
go build -o offload-perfstat ./cmd/offload-perfstat
sudo install -d -o root -g root -m 0755 /usr/local/libexec
sudo install -o root -g root -m 0755 offload-perfstat /usr/local/libexec/offload-perfstat
```

and give the user exactly one sudoers line (`visudo -f /etc/sudoers.d/offload-perfstat`):

```text
<user> ALL=(root) NOPASSWD: /usr/local/libexec/offload-perfstat
```

The host needs `/usr/bin/perf` (Debian package `linux-perf`; the wrapper does not
install it, see #8). The wrapper isolates something only when that one line is the
user's sole sudo right: where the user can already run any command through sudo
(a `NOPASSWD: ALL` rule, as cloud images often give the default user), the rule is
redundant and the wrapper separates nothing.

Do not give a rule for `perf` itself: `sudo perf stat … -- id -u` runs any command
as root. Without the rule, or when sudo would ask for a password, or when the
wrapper is not installed, the report says "PMU unavailable (… did not run …)";
stdin is the null device, nothing waits. The report prints a `PMU:` line with the
child's uid and gid. The wrapper chain is counted in every label alike, so
absolute counts include it and only the differences between labels are
meaningful.

## How it chooses cores

The agent reads `/proc/stat` twice and `/proc/loadavg`, groups logical CPUs by
physical core (a core is idle only when both its hardware threads are), keeps
4 physical cores free, skips `--avoid` cores, takes a
non-blocking file lock per core so concurrent offload runs never share one,
and starts `go` under `taskset` on exactly those CPUs. When the host is over
`--max-load` or has no idle core it queues for `--wait`, then refuses.

### Free disk floor

A run on a host whose disk is full fails inside `go build` with `no space left
on device`, and the result is void (go-fleettools/offload#9). Before it takes a
byte of the upload, the agent therefore reads the free space of the filesystem
that holds `~/.cache/offload` (`statfs`, following symlinks, so a `~/.cache`
that points at another disk is judged by that disk; the space counted is the
one an unprivileged user can allocate, `f_bavail`) and refuses with exit 80
when it is under the floor:

```text
offload: host ccdps-4 has 2800000 bytes free (0.0 GiB) under /home/ci/.cache/offload, below the floor of 5368709120 bytes (5.0 GiB); no run was started, pick another host or free space (--min-free-gb sets the floor)
```

The default floor is 5 GiB: a live run directory may grow to 4 GiB before it
is stopped, and the build cache grows beside it. The hosts measured in #9 (20
GiB root disk, 12 GiB of Go build cache) were void at 0 to 1.1 GiB free and
healthy at 11 to 12 GiB. `--min-free-gb X` changes it, `--min-free-gb 0` turns
the check off. A filesystem the agent cannot read never refuses a run (it says so on stderr).
Known limit: the check runs when a request arrives, before the run queue, so
runs started together all pass it against the same free space.

### Build cache bound

The go command trims its build cache (`~/.cache/offload/gocache`) by age only:
entries unused for five days, scanned once a day. A busy host therefore keeps
five days of entries however full its disk is (12 GiB on a 20 GiB disk in #9).
So, in the hourly cleanup, after the age trims, the agent compares the free
space with a target of twice the floor (10 GiB by default; `--min-free-gb`
lowers both, but never raises the target above that default, because the
cache is shared and one request must not empty it) and, if it is under, removes build cache entries, least recently
used first, until it is back above or the cache is empty. It is the same
`statfs` reading as the floor. Guarantees: it runs only while no run is live
(it holds every core lock, as the module cache trim does; a busy host skips it
until the next hour); it never follows a symlink out of the cache (a link
planted as a cache directory or entry is skipped, and listing and removal go
through an `os.Root` on the cache, so a directory swapped for a link in
between is refused); it lists at most 1048576 entries and stops after 30
seconds, listing included, the next cleanup going on. The budget also bounds
the work inside one entry: an entry is removed bottom-up, one unlink at a
time, each relative to an open directory, and the clock is read before every
unlink and before descending into every directory (on macOS one step costs more
the deeper it is, so the descent of a deep chain is charged too). A run that
spends half its budget descending before its first successful unlink (a
failed one is no progress) moves the directory it reached up to the top of the
entry (a rename to `.trimcut-<n>`, after checking that the path still names
that directory), which cuts the chain in two and leaves no chain deeper than
half a budget of descent. A
run cut by the budget keeps what it did, so the entry is smaller or shallower
and the next cleanup goes on from there; every run takes at least one step
whatever its budget, so a tree of any depth is gone after a bounded number of
runs. A directory is listed only through a descriptor checked to be the one
that was looked at, so a name swapped for a link to a sibling in between is
refused. After a cut the pressure trim stops (the
budget is its own) and the newer entries wait for the oldest to finish. The
module and fuzz cache removals and a finished run's removal have the same 30
second bound and the same progress. One descriptor is held per level of the
tree being descended; if one cannot be opened, that directory is removed by
`Root.RemoveAll`, which finishes but cannot be interrupted (on macOS its cost
grows about quadratically with depth) and does not chmod, so a read-only
subdirectory below it is reported. If a re-read of the free
space fails it stops rather than remove blind. `--min-free-gb
0` switches it off with the floor. It never removes the module cache or the
fuzz corpus; those keep their own size and age bounds.

### Free space in `offload status`

`offload status` prints a `free N bytes (X GiB) under <dir>` line after the
load, read from the same filesystem as the floor. A filesystem the agent cannot
read prints `free: unknown (...)` and the reason, never 0 bytes.

## Exit status

`go`'s own status, or: 64 usage, 71 host unreachable, 72 host over its load
threshold or without idle cores, 73 all slots taken (or other admissions held
the admission lock until the end of `--wait`), 74 request refused, 75
protocol error, 76 output or run-directory limit, 77 agent install failed;
80 host free disk under `--min-free-gb`; 81 a `--delegate` gave no verdict;
`startbench` adds 78 no A/A control and 79 end load over the gate.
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
  first. A directory a build or test left unreadable (mode 000, 100, 300) is
  made removable before it is listed, so it cannot pin the cap. The path is
  resolved one component at a time from the parent of the tree being removed
  (the tree's own name included) through an `os.Root`: a symlink on the way is
  refused, a component swapped for one after its check cannot lead out of the
  tree, and one swapped for a FIFO or a device is refused (`ENOTDIR`) instead
  of blocking the agent; a directory that can be opened
  is chmod'ed on its descriptor, one that cannot by `fchmodat` with
  `AT_SYMLINK_NOFOLLOW` on its parent's `os.Root` (macOS and the BSDs; Linux
  uses `fchmodat2`, or an `O_PATH|O_NOFOLLOW` descriptor through
  `/proc/self/fd`, and refuses when neither exists: the directory then stays).
  There is no by-name fallback. Limit: the standard library documents that a
  `Root.Chmod` on Unix can race; a name swapped for a link after the check is
  never chmod'ed itself and never followed out of its parent, but a link to a
  sibling inside the same parent, in the tree being deleted, can be. The cache
  trim also refuses a cache root (`gomod/cache/vcs`, `gocache/fuzz`) that has
  a symlink on the way below the agent base, and trims nothing under it; a link
  at `gomod/cache` or `gomod/cache/vcs` costs the cache files only, and the
  module trees beside it (`gomod/<module>@<version>`) are still trimmed. Limit:
  the units found under a checked root are then removed by path, so a link
  swapped in for the root between the check and the removal is not caught.
- With `-o dir/`, a build result is written only under a plain file name: never
  a Go source file (`*.go`), `go.mod`, `go.sum`, `go.work`, a makefile
  (`makefile`, `GNUmakefile`, `BSDmakefile`) or `*.mk`, nor any file the go
  command reads from a package directory (the extensions of go/build's own
  switch, which is the authority and a test reads from the installed GOROOT:
  `.c .h .cc .cpp .cxx .hh .hpp .hxx .m .f .F .for .f90 .s .S .sx .swig
  .swigcxx .syso`; a planted `zz_init_test.go` or `.c` constructor would run in
  your next `go test`), and
  on Windows never a device name, including `COM¹`..`COM³` and `LPT¹`..`LPT³`.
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
  the locks the owner). A type-checked test (go/types: any import alias, dot
  import or method value) scans every package of the module, for the host,
  linux, darwin and windows, and fails on a reference to ANY function of os,
  syscall, io/ioutil, io/fs, path/filepath, os/exec, archive/zip, archive/tar,
  net, net/http, plugin or debug/*, on any package variable of them
  (`http.DefaultClient`), or on any method of `os.Root`, an `fs.FS`, `net.Dialer`,
  `net.ListenConfig`, `net.Resolver`, `http.Dir`, `http.Client`, `http.Transport`,
  `http.Server` or `exec.Cmd`, unless it is in a table that names the package
  directory, the symbol and the reason (a row nothing uses fails too), or is a
  pure string/process function (`filepath.Join`, `os.Getenv`...). Methods of an
  open `*os.File`, `FileInfo` and `DirEntry` are not flagged: they act on a
  descriptor. It also fails on ANY USE of a type of `os`, `io/fs`, `os/exec`,
  `path/filepath`, `io/ioutil`, `net/http` or `plugin` that is not a plain
  descriptor or metadata type (`os.File`, `FileInfo`, `FileMode`, `DirEntry`...),
  and of `net.Dialer`, `net.ListenConfig` or `net.Resolver`, whatever the
  spelling (a variable, `new(T)`, a literal, an alias, an embedding, a
  conversion, an interface such as `http.FileSystem`), so a method called
  through an interface is caught where the value is made. It fails on an
  import of any standard-library package that is neither tracked nor on a
  reviewed inert list (`crypto/tls`, `text/template`, `html/template`,
  `net/rpc`, `os/user`, `unsafe`, `C`...), and of `golang.org/x/sys` (in
  `safeopen_*.go` too), on
  `//go:linkname`, on any cgo, C, assembly or syso
  file, on any Go file that no scanned platform builds (a custom build tag, an
  other architecture, a GOOS outside the seven read), and on any type error:
  each of host, windows, linux, darwin, freebsd, openbsd and netbsd is
  type-checked against its own standard library. A new `go.mod` dependency
  fails a test until it is named. This is a gate against a mistake, not a
  proof, and these stay out of scope: a path opened through a package that is
  on the inert list is not seen (each was reviewed to open none), nor is code of a dependency (the one dependency is named in a test
  and its source is not read); a table row is keyed by package directory and
  symbol, not by caller, so a second function of a directory may use a row
  written for the first; two files, `internal/agent/safeopen_unix.go`
  and `safeopen_windows.go` (named exactly, judged by the real file name, `//line`
  directives ignored), are exempt from the path rows (they are the safe path,
  reviewed by hand and by mutation tests); a package imported through a
  `testdata`, `vendor` or dot directory is refused, as it is never scanned;
  `time.LoadLocation` and the `syscall` DLL types count as openers, and
  `os.Setenv` is not treated as pure; the rows for `os.Chtimes` and `os.MkdirAll` follow a link
  (the final one, and an intermediate one) in the agent's own directories, and
  `os.Stat` and `os.Open` of `internal/tree` act on the user's own tree. The table
  allows stat, lstat, rename, remove, mkdir and the like, which act on a name
  and never follow a link; it does not make them safe against a swapped parent
  directory. Reads of `gc.stamp`, topology files and directory walks use the
  safe function. The agent is Unix only: it does not run on Windows at all
  (taking the run lock returns "unsupported"), the Windows build has no such
  checks (a stub), and CI only vets it. The same applies to the install lock and the
  cache trim: a trim skips while `install.lock` is a symlink, a FIFO, a
  directory, hard-linked or owned by another user, or while the locks
  directory is not safe (see below).
- One run directory is capped too, softly: the agent checks its size every 5
  seconds, and a run whose directory passes 4 GiB (half the `runs/` cap) is
  stopped with exit status 76 and the message `the run directory grew past N
  bytes (M measured); the run was stopped`. A run can overshoot the cap by what
  it writes between two checks (about 10 seconds with the walk itself). Sizes
  are disk blocks (directories included), a hard-linked file counts once, and a
  tree of more than four million entries, or 128 or more nested directory
  levels, counts as over any cap, and so does an entry the system cannot
  measure (a path longer than it accepts). Such a run is stopped the same way,
  but its message says `the run directory could not be measured (…)` and gives
  no size: none was measured. A directory removed during the walk counts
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
- The agent adds 022 to the host's umask for itself and the jobs it starts, so
  what a test creates is never writable by group or others. It only tightens: a
  host at 002 runs at 022, a host at 077 stays at 077 (in-process runs keep the
  caller's umask). Before each run, and before the upload, the agent closes its
  state directory (`~/.cache/offload`) and `runs/` in it to every other user
  (mode 0700; a setgid bit is kept when the user is in the directory's group:
  otherwise Linux clears it, and a system that refuses the `chmod` refuses the
  run), whatever an earlier umask left. The
  directories below (the installed agent, caches, locks) keep their modes: once
  it is closed, no other user can reach them by path. The state directory may be
  a symlink: its target is closed, even one shared on purpose (a group
  directory loses its group access). The run is refused if either directory belongs
  to another user, if `runs/` is a symlink, or if the `chmod` fails. Not covered:
  the parents of the state directory (`~/.cache`), those of its target when it is
  a symlink, and macOS ACLs are not examined; a process of another user that
  already held a directory below open keeps that access; installing the agent
  closes nothing, the first run does; and what another user planted while the
  directory was writable is not undone. If that may have happened, remove the
  state directory while no run or install is live.
- Installing the agent on the host by building it (`offload setup`, and the
  automatic install on the first command that finds no agent) takes the
  agent's `install.lock` (needs `flock(1)` on the host; the install is refused
  without it). It waits at most 600 seconds; if the lock is still held the
  script prints `could not take the agent's install lock` and exits 1, never
  installing unlocked. The cache trim skips silently while the lock is held
  and tries again at the next collection (at most an hour later), so it never
  cuts the module cache under an install. Uploading a binary with
  `--agent-binary` does not use the lock. The install script creates the lock
  directory (mode 0700) and the lock file (0600, created with `<>`, which never truncates an
  existing file) only when they are absent, whatever the host's
  umask, and repairs nothing: it never renames, truncates, chmods or removes an
  existing path. It refuses (exit 1, the path named) unless the directory is a
  real directory owned by the user that others cannot write to and that group
  can write to only when the group is the user's own (0700, 0755, 0750, 0775,
  0770 and setgid 02755 are accepted, and a directory with an ACL too), and the
  lock a regular file with one hard link owned by the user (tested with POSIX
  `find -prune -type -perm -user -group -links`); a symlink, a FIFO, a
  directory, a hard link, another user's file or directory, a world-writable
  directory or one writable by a foreign group is refused, and so is any of
  `id`, `find`, `flock` or the open failing. Group write is accepted only
  because the group is the user's own primary group (`id -g`); on a host where
  that group has other members, those members can swap the lock, so run
  `chmod go-w` on the directory there. The agent applies the same
  predicate (a test compares the two on fifteen shapes, the other-owner and
  foreign-group ones where the test may chown).
  **Upgrading from v0.2.1**: a locks directory made by v0.2.1 under a umask of
  022 (0755), 002 (0775), 027 or 077 is accepted as it is (each is tested). If
  a host refuses with a writable
  directory, run `chmod go-w` on the locks directory the message names; never
  remove it, since another install may hold the lock in it. The lock is opened
  read-write (`<>`), because NFSv4 refuses a lock on a read-only descriptor,
  a host whose `flock(1)` has no `-w` (BusyBox, so Alpine) is refused by the
  lock itself, and the message names that as one possible cause, not run
  unlocked. A failure of the lock setup stops the script before `go install` runs.
  The script is sent as `exec sh -c '<script>'`, so the user's login shell only
  has to parse that one line: it is tested under dash, bash, zsh, ksh, mksh,
  busybox sh, tcsh and fish (the `'\''` quoting reads the same in all eight;
  CI installs them). Where `sh` is mksh, descriptor 9 is closed when another
  program runs, so `find` and `flock` run with `9<&9`, which keeps it open for
  that command only; `go install` runs with `9>&-`, so its children never hold
  the lock after the script ends. The scripts contain no backslash (fish and
  tcsh read one inside single quotes differently; a test guards it).
  `tree.SafeCreate` opens without truncating, judges the descriptor (regular
  file, one link) and only then truncates, so a hard link is refused untouched. A same-user process that swaps the directory or the lock between
  the check and the open is not a boundary (it could write the module cache
  anyway); the open is done first, the descriptor judged (`-ef /dev/fd/9`),
  so a swapped link to an existing file is refused. A dangling symlink swapped
  in IS followed by the open (`<>` creates), so an empty file can appear
  wherever that link points; the script then refuses, but does not undo it.
  The lock is opened with `<>`, not noclobber. The lock tests need Linux
  (`/dev/fd`, `flock(1)`); they are built only on Linux (`//go:build linux`),
  so on macOS and Windows they are not compiled, and CI installs the shells
  and `flock` on the Linux lane only. On Linux they skip when `flock` or
  `/dev/fd` is missing and fail under `CI`.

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
