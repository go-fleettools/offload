package cli

import (
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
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
	return git("cat-file", "-e", "HEAD:./"+name) && git("diff", "--quiet", "HEAD", "--", name)
}

// Judge returns why command would run heavy work on this machine, or "".
func Judge(command string) string {
	for _, words := range segments(command) {
		if r := judgeSegment(words); r != "" {
			return r
		}
	}
	return ""
}

const tail = ` This machine is shared by ~25 sessions; heavy runs go to the offload hosts (fractal). ` +
	`If offload status exits 71 (host unreachable), ask the user. A module that needs this OS commits ` + WaiverFile + ` with its reason.`

func judgeSegment(w []string) string {
	w = stripPrefix(w)
	switch filepath.Base(head(w)) {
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
		// sh -c 'cmd', sh -ec 'cmd': the string is a command line of its own.
		for i, a := range w[1:] {
			if !strings.HasPrefix(a, "-") {
				break // a script file, read from disk: not visible here
			}
			if !strings.HasPrefix(a, "--") && strings.ContainsRune(a, 'c') && i+2 < len(w) {
				return Judge(w[i+2])
			}
		}
	case "eval":
		return Judge(strings.Join(w[1:], " "))
	}
	return ""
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
	cmd := strings.TrimSpace(name + " " + strings.Join(args, " "))
	switch {
	case fuzz:
		return "offload hook: `" + cmd + "` fuzzes on this machine; run `offload fuzz " + strings.Join(args, " ") + "`." + tail
	case bench:
		return "offload hook: `" + cmd + "` benchmarks on this machine; run `offload bench " + strings.Join(args, " ") + "`." + tail
	case !run:
		return "offload hook: `" + cmd + "` runs a whole suite on this machine; run `offload test " + strings.Join(args, " ") + "`, or select tests with -run." + tail
	}
	return ""
}

func judgeMutsweep(args []string) string {
	for i, a := range args {
		f, _, _ := flagOf(a)
		switch {
		case f == "h" || f == "help" || f == "hook":
			return ""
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

// stripPrefix drops variable assignments, the shell's reserved words, and the
// wrappers that run the rest of the line as a command (env, time, nice, nohup,
// command, exec, timeout).
func stripPrefix(w []string) []string {
	for len(w) > 0 {
		switch b := filepath.Base(w[0]); {
		case isAssignment(w[0]) || shellWords[w[0]]:
			w = w[1:]
		case b == "env":
			w = stripEnv(w[1:])
		case b == "time" || b == "nohup" || b == "command" || b == "exec":
			w = w[1:]
			for len(w) > 0 && strings.HasPrefix(w[0], "-") {
				w = w[1:]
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

// heredoc is a pending here-document: the line that ends it, and whether
// leading tabs are stripped before comparing (<<-).
type heredoc struct {
	delim string
	tabs  bool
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
// here-documents that start at s[i:], one after the other; a body that is
// never closed runs to the end of the command, as in the shell.
func skipBodies(s string, i int, pending []heredoc) int {
	for _, d := range pending {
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
		}
	}
	return i
}

// segments splits a shell command into the word lists of its simple
// commands: quotes and backslashes are honoured; ; & | && || newlines and
// parentheses separate commands. It is a reader for a gate, not a shell: a
// command built at run time (sh -c "$x") is invisible to it. A here-document's
// body is skipped: it is the command's input, not commands.
func segments(s string) [][]string {
	var (
		out     [][]string
		words   []string
		cur     strings.Builder
		inW     bool
		pending []heredoc
	)
	endWord := func() {
		if inW {
			words = append(words, cur.String())
			cur.Reset()
			inW = false
		}
	}
	endSeg := func() {
		endWord()
		if len(words) > 0 {
			out = append(out, words)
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
			endWord()
			var d heredoc
			d, i = readDelimiter(s, i+2)
			pending = append(pending, d)
		case c == '\n' && len(pending) > 0:
			endSeg()
			i = skipBodies(s, i+1, pending) - 1
			pending = nil
		case c == ';' || c == '&' || c == '|' || c == '\n' || c == '(' || c == ')':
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
