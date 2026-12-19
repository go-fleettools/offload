package cli

import (
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/go-hamadryad/hamadryad/cobra"
)

// WaiverFile, committed at the root of a module, lets that module's heavy runs
// stay on the local machine. Its first line is the reason, which is shown in
// review like any other committed file: a package that needs macOS (cgo on
// AppKit, Metal) cannot run on a linux/amd64 host.
const WaiverFile = ".offload-local"

// hookInput is the part of a Claude Code PreToolUse event the gate reads.
type hookInput struct {
	ToolName  string `json:"tool_name"`
	Cwd       string `json:"cwd"`
	ToolInput struct {
		Command string `json:"command"`
	} `json:"tool_input"`
}

type hookDecision struct {
	HookEventName            string `json:"hookEventName"`
	PermissionDecision       string `json:"permissionDecision"`
	PermissionDecisionReason string `json:"permissionDecisionReason"`
}

func addHook(root *cobra.Command) {
	root.AddCommand(&cobra.Command{
		Use:   "hook",
		Short: "PreToolUse gate: refuse a heavy go test, bench, fuzz or mutation sweep run on this machine",
		Long: `PreToolUse gate for Claude Code's Bash tool. It reads the event on stdin
and refuses a command that would run heavy work on the local machine,
naming the offload command that runs it on the shared host instead:

  go test / gotest without -run      the whole suite    -> offload test
  go test / gotest with -bench       benchmarks         -> offload bench
  go test / gotest with -fuzz        fuzzing            -> offload fuzz
  mutsweep whose runner is not offload                  -> mutsweep ... -- offload test

A run whose -exec is "offload exec", go test -c and -list are local-light and
allowed. A module whose root holds ` + WaiverFile + ` (first line: the reason,
committed) is allowed: its packages need this machine's OS.

An event it cannot read is allowed: a refusal is a verdict, and the gate
gives none about a command it did not see.

Settings: {"matcher": "Bash", "hooks": [{"type": "command", "command": "offload hook"}]}`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runHook(cmd.InOrStdin(), cmd.OutOrStdout())
		},
	})
}

func runHook(in io.Reader, out io.Writer) error {
	var ev hookInput
	if err := json.NewDecoder(io.LimitReader(in, 1<<20)).Decode(&ev); err != nil {
		return nil
	}
	if ev.ToolName != "Bash" || ev.ToolInput.Command == "" {
		return nil
	}
	reason := Judge(ev.ToolInput.Command)
	if reason == "" {
		return nil
	}
	if waiver(ev.Cwd) != "" {
		return nil
	}
	return json.NewEncoder(out).Encode(struct {
		H hookDecision `json:"hookSpecificOutput"`
	}{hookDecision{"PreToolUse", "deny", reason}})
}

// waiver returns the path of the waiver file of the module that holds dir,
// or "" when there is none.
func waiver(dir string) string {
	if dir == "" {
		return ""
	}
	// The walk stops when Dir stops moving (the root): that bound is the loop
	// condition, so the root itself is still examined.
	for d, prev := filepath.Clean(dir), ""; d != prev; prev, d = d, filepath.Dir(d) {
		if _, err := os.Stat(filepath.Join(d, "go.mod")); err == nil {
			p := filepath.Join(d, WaiverFile)
			if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() && fi.Size() > 0 && committed(d, WaiverFile) {
				return p
			}
			return ""
		}
	}
	return ""
}

// committed reports whether name, in dir, is in the commit HEAD names and the
// working copy holds that same content: a waiver written on the spot by the
// session it would excuse is not one, it has to go through review first.
func committed(dir, name string) bool {
	git := func(args ...string) bool {
		c := exec.Command("git", append([]string{"-C", dir}, args...)...)
		c.Stdin, c.Stdout, c.Stderr = nil, nil, nil
		return c.Run() == nil
	}
	return git("cat-file", "-e", "HEAD:./"+name) && git("diff", "--quiet", "--no-ext-diff", "--no-textconv", "HEAD", "--", name)
}

// Judge returns why command would run heavy work on this machine, or "".
// The session's shell may be bash or zsh, so the command is read as each of them
// would: it is refused when either would run heavy work.
func Judge(command string) string {
	seen := readings{}
	if r := judgeAs(command, bash, seen); r != "" {
		return r
	}
	return judgeAs(command, zsh, seen)
}

// reading is a text as one shell reads it.
type reading struct {
	text string
	sh   dialect
}

// readings are those already read. Each is read once, its commands being judged
// with those around it: a nested text that several shells may read would
// otherwise double the work at each level.
type readings map[reading]bool

// first reports whether r is new, and records it.
func (seen readings) first(r reading) bool {
	if seen[r] {
		return false
	}
	seen[r] = true
	return true
}

// judgeAs is Judge for one shell.
func judgeAs(command string, sh dialect, seen readings) string {
	if !seen.first(reading{command, sh}) {
		return ""
	}
	for _, c := range segments(command, sh, seen) {
		if r := judgeSegment(c.words, c.sh, seen); r != "" {
			return r
		}
	}
	return ""
}

// dialect is how a shell reads a redirection: whether the digits before it, in
// 30>log and 2&>log, name a descriptor or give the command an argument.
type dialect int

const (
	bash  dialect = iota // 30>log is a descriptor, 2&>log an argument
	zsh                  // the reverse
	posix                // dash and ksh: 30>log an argument; & ends the command in 2&>log
)

// dialectOf is the dialect of the shell called name. sh is read as bash, which
// it is on macOS.
func dialectOf(name string) dialect {
	switch name {
	case "zsh":
		return zsh
	case "dash", "ksh":
		return posix
	}
	return bash
}

// isDescriptor reports whether n digits before a redirection name its
// descriptor; amp says that its operator starts with & (&>, &>>).
func (d dialect) isDescriptor(n int, amp bool) bool {
	if amp {
		return d == zsh && n == 1
	}
	return d == bash || n == 1
}

const tail = ` This machine is shared by ~25 sessions; heavy runs go to the offload hosts (fractal). ` +
	`If offload status exits 71 (host unreachable), ask the user. A module that needs this OS commits ` + WaiverFile + ` with its reason.`

func judgeSegment(w []string, sh dialect, seen readings) string {
	w = stripPrefix(w)
	switch b := filepath.Base(head(w)); b {
	case "go":
		i := 1
		for i < len(w) && strings.HasPrefix(w[i], "-") {
			if w[i] == "-C" {
				i++
			}
			i++
		}
		if i < len(w) && w[i] == "test" {
			return judgeTest("go test", w[i+1:])
		}
	case "gotest":
		return judgeTest("gotest", w[1:])
	case "mutsweep":
		return judgeMutsweep(w[1:])
	case "sh", "bash", "zsh", "dash", "ksh":
		// sh -c 'cmd', bash -o pipefail -c 'cmd': the string is a command
		// line of its own, read by the shell named here.
		cmd, _ := shellArgs(w[1:])
		return judgeAs(cmd, dialectOf(b), seen)
	case "eval":
		return judgeAs(strings.Join(w[1:], " "), sh, seen)
	}
	return ""
}

// shells are the command words that run a shell.
var shells = map[string]bool{"sh": true, "bash": true, "zsh": true, "dash": true, "ksh": true}

// shellArgs reads a shell's arguments: the command string of -c ("" without
// one), and whether the shell reads its commands from standard input (no -c
// and no script file, or -s). The values of -o/-O/+o/+O, --rcfile and
// --init-file are skipped, so `bash -o pipefail -c cmd` finds cmd.
func shellArgs(args []string) (command string, stdin bool) {
	var c, s bool
	i := 0
	for ; i < len(args); i++ {
		a := args[i]
		if a == "--" || a == "-" {
			i++
			break
		}
		if a == "--rcfile" || a == "--init-file" {
			i++
			continue
		}
		if strings.HasPrefix(a, "--") {
			continue
		}
		dash := strings.HasPrefix(a, "-")
		if !dash && !strings.HasPrefix(a, "+") {
			break // the command string of -c, or a script file
		}
		c = c || dash && strings.ContainsRune(a, 'c')
		s = s || dash && strings.ContainsRune(a, 's')
		if strings.HasSuffix(a, "o") || strings.HasSuffix(a, "O") {
			i++ // the option's name: -o pipefail
		}
	}
	switch {
	case c && i < len(args):
		return args[i], false
	case c:
		return "", false
	}
	return "", s || i >= len(args)
}

// head is the command word of a segment, "" for a segment that is only a
// prefix (FOO=1, env): filepath.Base("") is ".", which names no gated tool,
// so an empty segment is allowed without a guard that could be deleted.
func head(w []string) string {
	for _, s := range w {
		return s
	}
	return ""
}

func judgeTest(name string, args []string) string {
	var run, bench, fuzz bool
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			break
		}
		f, v, hasV := flagOf(a)
		switch f {
		case "h", "help", "c", "list", "json-help":
			return ""
		case "exec":
			if !hasV && i+1 < len(args) {
				v = args[i+1]
			}
			if strings.HasPrefix(strings.TrimSpace(v), "offload") {
				return ""
			}
		case "run":
			if !hasV && i+1 < len(args) {
				v = args[i+1]
			}
			// -run '' selects every test: it is the whole suite.
			run = run || v != ""
		case "bench":
			if !hasV && i+1 < len(args) {
				v = args[i+1]
			}
			if v != "" && v != "^$" && v != "-" {
				bench = true
			}
		case "fuzz":
			fuzz = true
		}
	}
	q := quoteArgs(args)
	cmd := strings.TrimSpace(name + " " + q)
	switch {
	case fuzz:
		return "offload hook: `" + cmd + "` fuzzes on this machine; run `offload fuzz " + q + "`." + tail
	case bench:
		return "offload hook: `" + cmd + "` benchmarks on this machine; run `offload bench " + q + "`." + tail
	case !run:
		return "offload hook: `" + cmd + "` runs a whole suite on this machine; run `offload test " + q + "`, or select tests with -run." + tail
	}
	return ""
}

// quoteArgs joins args into a shell command line that gives them back as
// they are: a word holding anything but plain characters is single-quoted,
// so the command the refusal suggests can be pasted.
func quoteArgs(args []string) string {
	q := make([]string, len(args))
	for i, a := range args {
		q[i] = a
		if a == "" || strings.Trim(a, plain) != "" {
			q[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
		}
	}
	return strings.Join(q, " ")
}

const plain = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_./=:,+@%^-"

func judgeMutsweep(args []string) string {
	for i, a := range args {
		f, v, hasV := flagOf(a)
		switch {
		case f == "h" || f == "help" || f == "hook":
			return ""
		case f == "tally" && (!hasV || v == "true"):
			return "" // counts the refusals and runs nothing
		case a == "--":
			if i+1 < len(args) && filepath.Base(args[i+1]) == "offload" {
				return ""
			}
			return "offload hook: this mutation sweep runs its tests on this machine; give it offload as its runner: " +
				"`mutsweep ... -unread-exit 71-77 -- offload test -failfast ./...`." + tail
		}
	}
	return "offload hook: this mutation sweep runs `go test` on this machine for every mutant; give it offload as its runner: " +
		"`mutsweep ... -unread-exit 71-77 -- offload test -failfast ./...`." + tail
}

// flagOf splits "-name=value" or "--name" into its name and value.
func flagOf(a string) (name, value string, hasValue bool) {
	if !strings.HasPrefix(a, "-") || a == "-" || a == "--" {
		return "", "", false
	}
	a = strings.TrimLeft(a, "-")
	if k, v, ok := strings.Cut(a, "="); ok {
		return strings.TrimPrefix(k, "test."), v, true
	}
	return strings.TrimPrefix(a, "test."), "", false
}

// shellWords are the reserved words and grouping marks that may open a simple
// command without being it: `if ! go test ./...; then`, `{ go test ./...; }`.
var shellWords = map[string]bool{
	"!": true, "{": true, "}": true, "if": true, "then": true, "else": true,
	"elif": true, "do": true, "while": true, "until": true,
}

// wrappers run the rest of their line as a command, after options; each maps
// to its options that take a value (sudo -u root, xargs -n 1, caffeinate -t 60).
var wrappers = map[string]map[string]bool{
	"time":       {},
	"nohup":      {},
	"command":    {},
	"exec":       {"-a": true},
	"caffeinate": {"-t": true, "-w": true},
	"sudo": {"-u": true, "-g": true, "-C": true, "-D": true, "-h": true, "-p": true,
		"-r": true, "-t": true, "-T": true, "-U": true, "--user": true, "--group": true,
		"--close-from": true, "--chdir": true, "--host": true, "--prompt": true,
		"--role": true, "--type": true, "--command-timeout": true, "--other-user": true},
	"stdbuf":     {"-i": true, "-o": true, "-e": true},
	"arch":       {"-arch": true, "-e": true},
	"taskpolicy": {"-c": true, "-d": true, "-g": true, "-p": true, "-t": true, "-l": true},
	"xargs": {"-n": true, "-P": true, "-I": true, "-L": true, "-s": true, "-E": true,
		"-d": true, "-a": true, "-J": true, "-R": true, "-S": true},
}

// stripPrefix drops variable assignments, the shell's reserved words, and the
// wrappers that run the rest of the line as a command (env, nice, timeout and
// those of wrappers).
func stripPrefix(w []string) []string {
	for len(w) > 0 {
		valued, wrapper := wrappers[filepath.Base(w[0])]
		switch b := filepath.Base(w[0]); {
		case isAssignment(w[0]) || shellWords[w[0]]:
			w = w[1:]
		case b == "env":
			w = stripEnv(w[1:])
		case wrapper:
			w = w[1:]
			for len(w) > 0 && strings.HasPrefix(w[0], "-") {
				o := w[0]
				w = w[1:]
				if o == "--" {
					break
				}
				if valued[o] && len(w) > 0 {
					w = w[1:] // the option's value
				}
			}
		case b == "nice":
			w = w[1:]
			if len(w) > 0 && w[0] == "-n" {
				w = w[1:]
			}
			if len(w) > 0 && (strings.HasPrefix(w[0], "-") || isNumber(w[0])) {
				w = w[1:]
			}
		case b == "timeout":
			w = w[1:]
			for len(w) > 0 && strings.HasPrefix(w[0], "-") {
				if (w[0] == "-k" || w[0] == "-s" || w[0] == "--kill-after" || w[0] == "--signal") && len(w) > 1 {
					w = w[1:] // the option's value
				}
				w = w[1:]
			}
			if len(w) > 0 {
				w = w[1:] // the duration
			}
		default:
			return w
		}
	}
	return w
}

// stripEnv drops env's options, with the value of those that take one
// (-u NAME, -C DIR); -S STRING splits STRING into the command's words.
func stripEnv(w []string) []string {
	for len(w) > 0 && strings.HasPrefix(w[0], "-") {
		o := w[0]
		w = w[1:]
		switch {
		case o == "-u" || o == "--unset" || o == "-C" || o == "--chdir":
			if len(w) > 0 {
				w = w[1:]
			}
		case o == "-S" || o == "--split-string":
			if len(w) > 0 {
				w = append(strings.Fields(w[0]), w[1:]...)
			}
			return w
		case strings.HasPrefix(o, "--split-string="):
			return append(strings.Fields(strings.TrimPrefix(o, "--split-string=")), w...)
		}
	}
	return w
}

func isNumber(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func isAssignment(s string) bool {
	k, _, ok := strings.Cut(s, "=")
	if !ok || k == "" {
		return false
	}
	for i, r := range k {
		if r != '_' && (r < 'A' || r > 'Z') && (r < 'a' || r > 'z') && (i == 0 || r < '0' || r > '9') {
			return false
		}
	}
	return true
}

// heredoc is a pending here-document: the line that ends it, whether leading
// tabs are stripped before comparing (<<-), whether it feeds a descriptor other
// than standard input (3<<EOF), and the index of the command it is written
// after, or -1 when no word precedes it (<<EOF cat, (a; b) <<EOF).
type heredoc struct {
	delim    string
	tabs     bool
	notStdin bool
	at       int
}

// readDelimiter reads the word after "<<" at s[i:], quoted or bare, and
// returns it with the index of its last byte.
func readDelimiter(s string, i int) (heredoc, int) {
	var d heredoc
	if i < len(s) && s[i] == '-' {
		d.tabs = true
		i++
	}
	for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
		i++
	}
	var b strings.Builder
	for ; i < len(s); i++ {
		c := s[i]
		if c == '\'' || c == '"' {
			// An unterminated quote runs to the end: the word is the
			// rest of s, and i lands past it so the loop ends.
			w, _, _ := strings.Cut(s[i+1:], string(c))
			b.WriteString(w)
			i += len(w) + 1
			continue
		}
		if strings.IndexByte(" \t\n;&|<>()", c) >= 0 {
			break
		}
		if c != '\\' {
			b.WriteByte(c)
		}
	}
	d.delim = b.String()
	return d, i - 1
}

// skipBodies returns the index just past the bodies of the pending
// here-documents that start at s[i:], one after the other, and the bodies; a
// body that is never closed runs to the end of the command, as in the shell.
func skipBodies(s string, i int, pending []heredoc) (int, []string) {
	bodies := make([]string, 0, len(pending))
	for _, d := range pending {
		var body strings.Builder
		for i < len(s) {
			line, rest, found := strings.Cut(s[i:], "\n")
			if found {
				i = len(s) - len(rest)
			} else {
				i = len(s)
			}
			if d.tabs {
				line = strings.TrimLeft(line, "\t")
			}
			if line == d.delim {
				break
			}
			body.WriteString(line)
			body.WriteByte('\n')
		}
		bodies = append(bodies, body.String())
	}
	return i, bodies
}

// arithEnd returns the index of the last ")" of the arithmetic that starts at
// s[i:] ("$((" or "(("), or -1 when s[i:] is not arithmetic. Arithmetic is
// "((" whose inner parenthesis is closed by a ")" followed at once by ")";
// anything else is nested subshells, "((cd x && go test) )", whose commands
// must be read, as is an unterminated "((": it does not swallow what follows.
//
// closing is closers(s): looking the parenthesis up, rather than scanning for
// it from each "((", keeps a long run of open parentheses linear.
func arithEnd(s string, i int, closing map[int]int) int {
	if s[i] == '$' {
		i++
	}
	if !strings.HasPrefix(s[i:], "((") {
		return -1
	}
	if j, ok := closing[i+1]; ok && strings.HasPrefix(s[j+1:], ")") {
		return j + 1
	}
	return -1
}

// closers maps the index of each "(" of s to that of the ")" that closes it.
func closers(s string) map[int]int {
	var open []int
	closing := map[int]int{}
	for i := 0; i < len(s); i++ {
		switch {
		case s[i] == '(':
			open = append(open, i)
		case s[i] == ')' && len(open) > 0:
			closing[open[len(open)-1]] = i
			open = open[:len(open)-1]
		}
	}
	return closing
}

// command is a simple command: its words, and the shell that reads them.
type command struct {
	words []string
	sh    dialect
}

// stdinShells returns the shells, among the commands from index from on, that
// read their commands from standard input: those with neither -c nor a script
// (bash, cat <<EOF | sh). It gives the dialect of each by the index of its
// command, and the distinct dialects.
func stdinShells(cmds []command, from int) (byCommand map[int]dialect, all []dialect) {
	byCommand = map[int]dialect{}
	for i := from; i < len(cmds); i++ {
		w := stripPrefix(cmds[i].words)
		b := filepath.Base(head(w))
		if !shells[b] {
			continue
		}
		if _, stdin := shellArgs(w[1:]); stdin {
			d := dialectOf(b)
			byCommand[i] = d
			if !slices.Contains(all, d) {
				all = append(all, d)
			}
		}
	}
	return byCommand, all
}

// segments splits a shell command into the word lists of its simple
// commands: quotes and backslashes are honoured; ; & | && || newlines and
// parentheses separate commands. It is a reader for a gate, not a shell: a
// command built at run time (sh -c "$x") is invisible to it. A here-document's
// body is the command's input, not commands, unless a shell on its line reads
// commands from standard input: then its commands are read as well. Comments
// are skipped, and arithmetic ($(( )), (( ))) is one word, so its << is not a
// here-document. A redirection (2>&1, >log, < in, &>x) is not a word of its
// command, wherever it stands on the line; a command substituted into its
// target is read. sh is the shell that reads s; a body in seen is not read again.
func segments(s string, sh dialect, seen readings) []command {
	closing := closers(s)
	var (
		dup       bool // standard input is a copy of another descriptor (<&3) on this line
		out       []command
		words     []string
		cur       strings.Builder
		inW       bool
		target    bool // the next word is a redirection's target
		pending   []heredoc
		lineStart int // index in out of the first command of the current line
	)
	endWord := func() {
		if inW {
			if !target {
				words = append(words, cur.String())
			}
			cur.Reset()
			inW = false
			target = false
		}
	}
	// endBeforeRedirection ends the word that the operator at s[i] follows,
	// and drops it when it is the operator's file descriptor: unquoted digits,
	// which it returns. Digits that are the previous redirection's target (the
	// 1 of 2>&1<<E) are not one.
	endBeforeRedirection := func(i int) (fd string) {
		w := cur.String()
		if !target && isNumber(w) && strings.HasSuffix(s[:i], w) && sh.isDescriptor(len(w), s[i] == '&') {
			fd = w
			cur.Reset()
			inW = false
		}
		endWord()
		return fd
	}
	endSeg := func() {
		endWord()
		target = false
		if len(words) > 0 {
			out = append(out, command{words, sh})
			words = nil
		}
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\'':
			inW = true
			j := strings.IndexByte(s[i+1:], '\'')
			if j < 0 {
				cur.WriteString(s[i+1:])
				i = len(s)
				break
			}
			cur.WriteString(s[i+1 : i+1+j])
			i += j + 1
		case c == '"':
			inW = true
			for i++; i < len(s) && s[i] != '"'; i++ {
				if s[i] == '\\' && i+1 < len(s) {
					i++
				}
				cur.WriteByte(s[i])
			}
		case c == '\\' && i+1 < len(s):
			i++
			if s[i] != '\n' {
				inW = true
				cur.WriteByte(s[i])
			}
		case c == '<' && strings.HasPrefix(s[i:], "<<") && !strings.HasPrefix(s[i:], "<<<"):
			// A here-document: its body is data for the command, not commands.
			fd := endBeforeRedirection(i)
			var d heredoc
			d, i = readDelimiter(s, i+2)
			d.notStdin, d.at = strings.Trim(fd, "0") != "", -1
			if len(words) > 0 {
				d.at = len(out)
			}
			pending = append(pending, d)
		case c == '<' || c == '>' || sh != posix && strings.HasPrefix(s[i:], "&>"):
			// A redirection: the operator (< > >> <<< <> >& <& >| &> &>>, and
			// zsh's >! >>! >&| >&! &>| &>!) and the word after it.
			fd := endBeforeRedirection(i)
			// Which descriptor is copied is not looked at: it may be a variable,
			// or a copy of a copy. <&- copies none, it closes standard input.
			if from, ok := strings.CutPrefix(s[i:], "<&"); ok && strings.Trim(fd, "0") == "" && !strings.HasPrefix(from, "-") {
				dup = true
			}
			for i+1 < len(s) && (s[i+1] == '<' || s[i+1] == '>') {
				i++
			}
			if i+1 < len(s) && s[i+1] == '&' {
				i++
			}
			if i+1 < len(s) && (s[i+1] == '|' || s[i+1] == '!') {
				i++
			}
			target = true
		case c == '#' && !inW:
			// A comment runs to the end of its line; the newline still separates.
			for i+1 < len(s) && s[i+1] != '\n' {
				i++
			}
		case (c == '$' || (c == '(' && !inW)) && arithEnd(s, i, closing) >= 0:
			// Arithmetic: one word, so its << is a shift.
			e := arithEnd(s, i, closing)
			inW = true
			cur.WriteString(s[i : e+1])
			i = e
		case c == '\n':
			endSeg()
			if len(pending) > 0 {
				var bodies []string
				i, bodies = skipBodies(s, i+1, pending)
				i--
				// A body is read by the shell it is written after, if any. Else any
				// shell of the line may read it (cat <<E | bash, (zsh; bash) <<E).
				byCommand, all := stdinShells(out, lineStart)
				for k, d := range pending {
					if d.notStdin && !dup {
						continue
					}
					readers := slices.Clone(all)
					if own, ok := byCommand[d.at]; ok {
						readers = []dialect{own}
					}
					// A shell started inside the body takes over the rest of it
					// (bash <<E, then a line that says zsh): it is a reader too.
					for n := 0; n < len(readers); n++ {
						if r := readers[n]; seen.first(reading{bodies[k], r}) {
							inside := segments(bodies[k], r, seen)
							_, more := stdinShells(inside, 0)
							readers = append(readers, more...)
							out = append(out, inside...)
						}
					}
				}
				pending = nil
			}
			dup = false
			lineStart = len(out)
		case c == ';' || c == '&' || c == '|' || c == '(' || c == ')':
			endSeg()
		case c == ' ' || c == '\t':
			endWord()
		default:
			inW = true
			cur.WriteByte(c)
		}
	}
	endSeg()
	return out
}
