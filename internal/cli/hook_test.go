package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestJudge(t *testing.T) {
	for _, c := range []struct {
		cmd  string
		want string // "" = allowed, else a word the refusal must hold
	}{
		// whole suites
		{"go test ./...", "offload test ./..."},
		{"go test .", "offload test ."},
		{"gotest ./...", "offload test ./..."},
		{"go test -count=1 -race ./...", "whole suite"},
		{"cd x && go test ./... </dev/null > out.txt 2>&1", "whole suite"},
		{"GOMAXPROCS=4 go test ./...", "whole suite"},
		{"timeout 600 go test ./...", "whole suite"},
		{"nice -n 10 go test ./...", "whole suite"},
		{"env -i go test ./...", "whole suite"},
		{"/usr/local/go/bin/go test ./...", "whole suite"},
		{"go -C sub test ./...", "whole suite"},
		{"git status; go test ./...", "whole suite"},
		{"(go test ./...)", "whole suite"},
		{"go vet . && go test .", "whole suite"},
		// benchmarks and fuzzing
		{"go test -run '^$' -bench . ./...", "offload bench"},
		{"go test -bench=Foo -run X .", "offload bench"},
		{"gotest -run Foo -test.bench=. .", "offload bench"},
		{"go test -run=XXX -fuzz FuzzParse .", "offload fuzz"},
		// mutation sweeps
		{"mutsweep -diff origin/main", "mutation sweep"},
		{"~/.local/bin/mutsweep -timeout 15m -diff origin/main -- go test ./...", "mutation sweep"},
		{"mutsweep -diff origin/main -unread-exit 71-77 -- offload test -failfast ./...", ""},
		// a cross-target runner is reached through offload, whose allow-list holds it
		{"mutsweep -diff origin/main -unread-exit 71-77,81 -- offload test --delegate /opt/qemutest -root . ./...", ""},
		{"mutsweep -diff origin/main -- ~/.local/bin/offload test ./...", ""},
		{"mutsweep -h", ""},
		{"mutsweep -dir . -diff origin/main -tally", ""},
		{"mutsweep -tally=true", ""},
		{"mutsweep -tally=false -- go test ./...", "mutation sweep"},
		// a positional value spelled like an allowed flag is not that flag
		{"mutsweep -dir hook -- go test ./...", "mutation sweep"},
		// reserved words and groups open a command without being it
		{"if ! go test ./...; then echo red; fi", "whole suite"},
		{"{ go test ./... ; } | tail", "whole suite"},
		{"while true; do go test ./...; done", "whole suite"},
		{"if true; then echo ok; fi", ""},
		// env options that take a value, and env -S
		{"env -u GOFLAGS go test ./...", "whole suite"},
		{"env -C sub go test ./...", "whole suite"},
		{"env --unset=GOFLAGS go test ./...", "whole suite"},
		{"env -S 'go test ./...'", "whole suite"},
		{"env --split-string='go test ./...'", "whole suite"},
		{"env -u GOFLAGS go test -run TestX .", ""},
		// an empty -run selects every test
		{"go test -run '' ./...", "whole suite"},
		{"go test -run= ./...", "whole suite"},
		{"go test -run '' -run TestX .", ""},
		// a command line given as a string
		{"bash -c 'go test ./...'", "whole suite"},
		{"sh -ec 'go vet . && go test ./...'", "whole suite"},
		{"eval go test ./...", "whole suite"},
		{"bash -c 'go test -run X .'", ""},
		{"bash script.sh -c 'go test ./...'", ""},
		{"sh -c", ""},
		// a here-document's body is data
		{"git commit -F - <<'EOF'\ngo test ./...\nEOF", ""},
		{"cat <<EOF\ngo test ./...", ""},
		{"cat <<< 'go test ./...'", ""},
		{"cat <<EOF\nx\nEOF\ngo test ./...", "whole suite"},
		{"cat <<-\"EOF\"\n\tgo test ./...\n\tEOF\ngo test ./...", "whole suite"},
		{"cat <<A <<B\ngo test ./...\nA\ngo test ./...\nB\ngo test ./...", "whole suite"},
		{"cat <<A <<B\ngo test ./...\nA\ngo test ./...\nB\necho done", ""},
		{"cat <<E\\OF; echo\ngo test ./...\nEOF\ngo test .", "offload test ."},
		{"cat <<'unterminated\ngo test ./...", ""},
		// ... unless a shell on its line reads commands from it
		{"bash <<'EOF'\ngo test ./...\nEOF", "whole suite"},
		{"cat <<EOF | bash\ngo test ./...\nEOF", "whole suite"},
		{"cat <<EOF | sh -s -- x\ngo test ./...\nEOF", "whole suite"},
		{"cat <<EOF | grep x\ngo test ./...\nEOF", ""},
		{"bash -c 'cat' <<EOF\ngo test ./...\nEOF", ""},
		{"bash x.sh <<EOF\ngo test ./...\nEOF", ""},
		{"bash >log 2>&1 <<EOF\ngo test ./...\nEOF", "whole suite"},
		// a redirection before the command does not hide it, nor one inside it
		{"> log go test ./...", "whole suite"},
		{"2>/dev/null go test ./...", "whole suite"},
		{"go 2>log test ./...", "whole suite"},
		{"bash 2>log -c 'go test ./...'", "whole suite"},
		{"echo x > $(go test ./...)", "whole suite"},
		{"go test > -run ./...", "whole suite"},
		{"go test ./internal/cli/ </dev/null", "run `offload test ./internal/cli/`"},
		{"go test -bench . ./x > out.txt 2>&1", "run `offload bench -bench . ./x`"},
		{"go test -run TestFoo . 2>&1 | tail", ""},
		// a here-document glued to a redirection's target
		{"2>&1<<E go test ./...\nE", "whole suite"},
		{"go >&2<<E test ./...\nE", "whole suite"},
		{"2>&1<<E bash\ngo test ./...\nE", "whole suite"},
		// a here-document on another descriptor is not the shell's commands
		{"bash 3<<E\ngo test ./...\nE", ""},
		{"bash 0<<E\ngo test ./...\nE", "whole suite"},
		{"bash 3<<A <<B\nls\nA\ngo test ./...\nB", "whole suite"},
		{"bash 3<<A <<B\ngo test ./...\nA\nls\nB", ""},
		// digits one shell reads as a descriptor and the other as an argument
		{"timeout 30>log go test ./...", "whole suite"},
		{"timeout 2&>log go test ./...", "whole suite"},
		{"xargs -n 10>log go test", "whole suite"},
		{"go 10>log test ./...", "whole suite"},
		{"go 2&>log test ./...", "whole suite"},
		{"10>log go test ./...", "whole suite"},
		{"2&>log go test ./...", "whole suite"},
		{"FOO=1 2&>log go test ./...", "whole suite"},
		{"timeout -k 10>log 30 go test ./...", "whole suite"},
		{"timeout 22>log 30 go test ./...", "whole suite"},
		{"go test -run X -bench 10>log", "offload bench"},
		{"go test -run X 10>log .", ""},
		// ... a nested shell reads its own command line, in its own way
		{"bash -c 'timeout 30>log 60 go test ./...'", "whole suite"},
		{"bash -c 'timeout 30>log go test ./...'", ""},
		{"zsh -c 'timeout 30>log go test ./...'", "whole suite"},
		{"zsh -c 'timeout 30>log 60 go test ./...'", ""},
		{"eval 'timeout 30>log go test ./...'", "whole suite"},
		{"eval 'timeout 30>log 60 go test ./...'", "whole suite"},
		// ... but a here-document is read as every shell would: one started inside
		// it takes over the rest, so bash's own reading does not clear it
		{"bash <<E\ntimeout 30>log go test ./...\nE", "whole suite"},
		{"cat <<E\ntimeout 30>log go test ./...\nE", ""},
		{"zsh <<E\ntimeout 30>log go test ./...\nE", "whole suite"},
		// another descriptor's here-document, made standard input
		{"bash 3<<E <&3\ngo test ./...\nE", "whole suite"},
		{"cat 3<<E 0<&3 | bash\ngo test ./...\nE", "whole suite"},
		{"bash 3<<E 4<&3\ngo test ./...\nE", ""},
		{"cat <&3\nbash 3<<E\ngo test ./...\nE", ""},
		{"bash 12<<E <&12\ngo test ./...\nE", "whole suite"},
		{"bash 3<<E <&-\ngo test ./...\nE", ""},
		{"bash 3<<E <&$x\ngo test ./...\nE", "whole suite"},
		{"bash 3<<E 4<&3 <&4\ngo test ./...\nE", "whole suite"},
		// dash and ksh take 30 as an argument, and end the command at the & of &>
		{"dash -c 'echo 2&>log go test ./...'", "whole suite"},
		{"bash -c 'echo 2&>log go test ./...'", ""},
		{"dash -c 'timeout 30>log go test ./...'", "whole suite"},
		{"ksh -c 'timeout 2&>log go test ./...'", "whole suite"},
		{"dash <<E\ntimeout 30>log go test ./...\nE", "whole suite"},
		// several here-documents, shells and groups on one line
		{"bash <<A; zsh <<B\nls\nA\ntimeout 30>log go test ./...\nB", "whole suite"},
		{"zsh <<A; bash <<B\nls\nA\ntimeout 30>log go test ./...\nB", "whole suite"},
		{"bash -c 'zsh <<E\neval \"timeout 30>log go test ./...\"\nE'", "whole suite"},
		{"(cat; bash) <<E\ngo test ./...\nE", "whole suite"},
		{"(zsh; bash) <<E\ntimeout 30>log go test ./...\nE", "whole suite"},
		{"{ bash; zsh; } <<E\ntimeout 2&>log go test ./...\nE", "whole suite"},
		{"(cat; zsh) <<E | bash\ntimeout 30>log go test ./...\nE", "whole suite"},
		{"<<E zsh\ntimeout 30>log go test ./...\nE", "whole suite"},
		// ... and a shell the body starts, which takes over the rest
		{"bash <<E\nzsh\ntimeout 30>log go test ./...\nE", "whole suite"},
		{"zsh <<E\nbash\ntimeout 2&>log go test ./...\nE", "whole suite"},
		{"bash <<E\nbash\nzsh\ntimeout 30>log go test ./...\nE", "whole suite"},
		{"bash <<E\nzsh\ndash\ntimeout 2&>log go test ./...\nE", "whole suite"},
		{"bash <<E\nbash -c zsh\ntimeout 30>log go test ./...\nE", "whole suite"},
		{"bash <<E\nzsh -c S\ntimeout 30>log go test ./...\nE", "whole suite"},
		{"bash <<E\nzsh /dev/stdin\ntimeout 30>log go test ./...\nE", "whole suite"},
		{"zsh <<E\neval ksh\ntimeout 2&>log go test ./...\nE", "whole suite"},
		{"dash <<E $(bash)\ntimeout 30>log go test ./...\nE", "whole suite"},
		// zsh's forced and combined redirections
		{">! log go test ./...", "whole suite"},
		{">>! log go test ./...", "whole suite"},
		{">>&| log go test ./...", "whole suite"},
		{"&>! log go test ./...", "whole suite"},
		// comments
		{"# it's slow\ngo test ./...", "whole suite"},
		{"ls # later; go test ./...", ""},
		{"echo a#b; go test ./...", "whole suite"},
		// arithmetic: << is a shift, not a here-document
		{"echo $((1<<2))\ngo test ./...", "whole suite"},
		{"((x = 1 << 2))\ngo test ./...", "whole suite"},
		{"((cd sub && go test ./...) )", "whole suite"},
		{"((cd sub && go vet ./...) ); go test ./...", "whole suite"},
		{"echo $( (go test ./...) )", "whole suite"},
		{"echo $((1 + (2 * 3)))\ngo test ./...", "whole suite"},
		{"((x\ngo test ./...", "whole suite"},
		{"echo $(true; (go test ./...))", "whole suite"},
		{"(true; (go test ./...))", "whole suite"},
		{"((x = 1 << 2)) <<EOF\ngo test ./...\nEOF", ""},
		{"stdbuf -oL go test ./...", "whole suite"},
		{"stdbuf -o L go test ./...", "whole suite"},
		{"arch -arm64 go test ./...", "whole suite"},
		{"sudo --user root go test ./...", "whole suite"},
		{"taskpolicy -b go test ./...", "whole suite"},
		// shell options before -c
		{"bash -o pipefail -c 'go test ./...'", "whole suite"},
		{"bash -O extglob -c 'go test ./...'", "whole suite"},
		{"bash +x -c 'go test ./...'", "whole suite"},
		{"bash --norc -c 'go test ./...'", "whole suite"},
		{"bash --rcfile x -c 'go test ./...'", "whole suite"},
		// wrappers
		{"caffeinate -i go test ./...", "whole suite"},
		{"caffeinate -t 60 go test ./...", "whole suite"},
		{"sudo -u x go test ./...", "whole suite"},
		{"go list ./... | xargs go test", "whole suite"},
		{"xargs -n 1 go test < pkgs", "whole suite"},
		{"exec -a name go test ./...", "whole suite"},
		{"sudo -u x -- go test ./...", "whole suite"},
		// nothing left once the prefix is stripped
		{"FOO=1", ""},
		{"env", ""},
		// nice "" runs the empty command, not go
		{`nice "" go test ./...`, ""},
		// light or remote: allowed
		{"go test -run TestFoo .", ""},
		{"gotest -run 'TestA|TestB' -v .", ""},
		{"go test -run=TestFoo -bench=^$ .", ""},
		{"go test -c -o x.test .", ""},
		{"go test -list . ./...", ""},
		{"go test -h", ""},
		{`go test -exec "offload exec" ./...`, ""},
		{"go test -exec=offload\\ exec ./...", ""},
		{"offload test ./...", ""},
		{"offload bench -bench . .", ""},
		{"go build ./...", ""},
		{"go vet ./...", ""},
		{"echo 'go test ./...'", ""},
		{"git commit -m \"go test ./...\"", ""},
		{"gofmt -l .", ""},
		{"", ""},
	} {
		got := Judge(c.cmd)
		switch {
		case c.want == "" && got != "":
			t.Errorf("Judge(%q) refused, want allowed: %s", c.cmd, got)
		case c.want != "" && got == "":
			t.Errorf("Judge(%q) allowed, want a refusal naming %q", c.cmd, c.want)
		case c.want != "" && !strings.Contains(got, c.want):
			t.Errorf("Judge(%q) = %q, want it to name %q", c.cmd, got, c.want)
		}
	}
}

func TestSegments(t *testing.T) {
	for _, c := range []struct {
		in   string
		want string
	}{
		{`a b; c`, `[a b] [c]`},
		{`a 'b c' "d \" e" f\ g`, `[a b c d " e f g]`},
		{"a \\\nb", `[a b]`},
		{`a && b || c | d & e`, `[a] [b] [c] [d] [e]`},
		{`a 'unterminated`, `[a unterminated]`},
		{`a ''`, `[a ]`},
		{"(a)\nb", `[a] [b]`},
		// redirections are not words of their command
		{`a </dev/null > out 2>&1 b`, `[a b]`},
		{`a b>c d`, `[a b d]`},
		{`a >>x <<<y <>z >|w b`, `[a b]`},
		{`a &>x b`, `[a b]`},
		{`a &>>x b`, `[a b]`},
		{`a 2>&- 10<&3 b`, `[a b]`},
		{`> x a b`, `[a b]`},
		{`a > 'b c' d`, `[a d]`},
		{`a 3>x b`, `[a b]`},
		{`a 2>&1>x b`, `[a b]`},
		{`a >!x >&|y b`, `[a b]`},
		{`a x2>y b`, `[a x2 b]`},
		{`a '2'>y b`, `[a 2 b]`},
		{`a '>' ">x" \<`, `[a > >x <]`},
		{`a >; b c`, `[a] [b c]`},
		{"a >\nb c", `[a] [b c]`},
		{`a > $(b c)`, `[a] [b c]`},
		{`a > >(b c)`, `[a] [b c]`},
		{`a <(b c)`, `[a] [b c]`},
		{`a >`, `[a]`},
		{"a 0<<E b\nx\nE\nc", `[a b] [c]`},
	} {
		if got := joinSegments(c.in, bash); got != c.want {
			t.Errorf("segments(%q) = %s, want %s", c.in, got, c.want)
		}
	}
	// Where the shells differ.
	for _, c := range []struct {
		in   string
		want [3]string // bash, zsh, posix
	}{
		{`a 3>x b`, [3]string{`[a b]`, `[a b]`, `[a b]`}},
		{`a 30>x b`, [3]string{`[a b]`, `[a 30 b]`, `[a 30 b]`}},
		{`a 3&>x b`, [3]string{`[a 3 b]`, `[a b]`, `[a 3] [b]`}},
		{`a 30&>x b`, [3]string{`[a 30 b]`, `[a 30 b]`, `[a 30] [b]`}},
	} {
		for i, sh := range []dialect{bash, zsh, posix} {
			if got := joinSegments(c.in, sh); got != c.want[i] {
				t.Errorf("segments(%q) as dialect %d = %s, want %s", c.in, sh, got, c.want[i])
			}
		}
	}
}

func joinSegments(in string, sh dialect) string {
	var parts []string
	for _, c := range segments(in, sh, readings{}) {
		parts = append(parts, "["+strings.Join(c.words, " ")+"]")
	}
	return strings.Join(parts, " ")
}

// The hook runs before every command: its time must not grow with the square
// of the command's length. The first of these once took 39 s.
func TestJudgeIsLinear(t *testing.T) {
	const size = 1 << 20
	for _, unit := range []string{"a 10>x ", "A=1 10>x ", "(", "$(( "} {
		start := time.Now()
		if got := Judge(strings.Repeat(unit, size/len(unit))); got != "" {
			t.Errorf("%q repeated is refused: %s", unit, got)
		}
		if d := time.Since(start); d > 10*time.Second {
			t.Errorf("%q repeated to 1 MiB took %v", unit, d)
		}
	}
}

// Kept before TestJudgeNestedBodies: without this, that one never ends, and with
// -failfast this one says so at once.
func TestReadingsFirst(t *testing.T) {
	seen := readings{}
	for _, c := range []struct {
		r    reading
		want bool
	}{
		{reading{"a", bash}, true},
		{reading{"a", bash}, false},
		{reading{"a", zsh}, true},
		{reading{"b", bash}, true},
		{reading{"a", zsh}, false},
	} {
		if got := seen.first(c.r); got != c.want {
			t.Errorf("first(%v) = %v, want %v", c.r, got, c.want)
		}
	}
}

// A command line already judged for a shell is not judged again for it, and still
// is for another.
func TestJudgeAsReadsOnce(t *testing.T) {
	const suite = "go test ./..."
	seen := readings{}
	for _, c := range []struct {
		sh   dialect
		want bool
	}{{bash, true}, {bash, false}, {zsh, true}, {zsh, false}} {
		if got := judgeAs(suite, c.sh, seen); (got != "") != c.want {
			t.Errorf("judgeAs(%q, %v) = %q, want a refusal: %v", suite, c.sh, got, c.want)
		}
	}
}

// Each level may be read by three shells: reading each text once per shell keeps
// 200 levels from being 3^200 readings.
func TestJudgeNestedBodies(t *testing.T) {
	nested := strings.Repeat("(bash; zsh; dash) <<E\n", 200)
	if got := Judge(nested + "ls"); got != "" {
		t.Errorf("nested bodies running ls are refused: %s", got)
	}
	if got := Judge(nested + "go test ./..."); !strings.Contains(got, "whole suite") {
		t.Errorf("nested bodies running the suite: got %q, want a refusal", got)
	}
}

func TestReadDelimiter(t *testing.T) {
	for _, c := range []struct {
		in    string
		delim string
		tabs  bool
		end   int // index of the delimiter's last byte
	}{
		{"EOF\nx", "EOF", false, 2},
		{"'EOF' x", "EOF", false, 4},
		{"-\"E O\";", "E O", true, 5},
		{" E\\OF|", "EOF", false, 4},
		{"'EOF", "EOF", false, 4},
		{"'E\nx", "E\nx", false, 4},
		{"A'B", "AB", false, 3},
	} {
		d, end := readDelimiter(c.in, 0)
		if d.delim != c.delim || d.tabs != c.tabs || end != c.end {
			t.Errorf("readDelimiter(%q) = {%q %v} %d, want {%q %v} %d",
				c.in, d.delim, d.tabs, end, c.delim, c.tabs, c.end)
		}
	}
}

func TestShellArgs(t *testing.T) {
	for _, c := range []struct {
		args    []string
		command string
		stdin   bool
	}{
		{nil, "", true},
		{[]string{"-c", "go test"}, "go test", false},
		{[]string{"-ec", "go test"}, "go test", false},
		{[]string{"-o", "pipefail", "-c", "go test"}, "go test", false},
		{[]string{"-O", "extglob", "-c", "go test"}, "go test", false},
		{[]string{"+x", "-c", "go test"}, "go test", false},
		{[]string{"--rcfile", "-c", "-c", "go test"}, "go test", false},
		{[]string{"--norc", "-c", "go test"}, "go test", false},
		{[]string{"-c"}, "", false},
		{[]string{"-s", "x"}, "", true},
		{[]string{"-x"}, "", true},
		{[]string{"--", "x.sh"}, "", false},
		{[]string{"-"}, "", true},
		{[]string{"x.sh", "-c", "go test"}, "", false},
	} {
		command, stdin := shellArgs(c.args)
		if command != c.command || stdin != c.stdin {
			t.Errorf("shellArgs(%q) = %q %v, want %q %v", c.args, command, stdin, c.command, c.stdin)
		}
	}
}

func TestQuoteArgs(t *testing.T) {
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"-run", "TestA|TestB", "./..."}, "-run 'TestA|TestB' ./..."},
		{[]string{"-run", ""}, "-run ''"},
		{[]string{"it's"}, `'it'\''s'`},
		{[]string{"-count=1", "./x/..."}, "-count=1 ./x/..."},
	} {
		if got := quoteArgs(c.args); got != c.want {
			t.Errorf("quoteArgs(%q) = %q, want %q", c.args, got, c.want)
		}
	}
	got := Judge(`go test -tags "a b" ./...`)
	if !strings.Contains(got, "offload test -tags 'a b' ./...") {
		t.Errorf("the suggestion lost its quotes: %s", got)
	}
}

func TestStripPrefix(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"A=1 B=2 go", "go"},
		{"timeout -k 5 60 go", "go"},
		{"nice -5 go", "go"},
		{"nice go", "go"},
		{"command exec nohup time go", "go"},
		{"1A=x go", "1A=x go"},
		{"=x go", "=x go"},
		{"timeout", ""},
		{"! { if go", "go"},
		{"env -u X -C d -i go", "go"},
		{"env -u", ""},
		{"env -S", ""},
	} {
		if got := strings.Join(stripPrefix(strings.Fields(c.in)), " "); got != c.want {
			t.Errorf("stripPrefix(%q) = %q, want %q", c.in, got, c.want)
		}
	}
	if got := strings.Join(stripPrefix([]string{"env", "-S", "go test", "./..."}), " "); got != "go test ./..." {
		t.Errorf("env -S: %q", got)
	}
}

// gitCommit makes dir a repository (again, harmlessly) and commits the files written in it so far.
func gitCommit(t *testing.T, dir string) {
	t.Helper()
	for _, args := range [][]string{
		{"init", "-q"},
		{"add", "-A"},
		{"-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false",
			"commit", "-q", "--allow-empty", "-m", "fixture"},
	} {
		c := exec.Command("git", append([]string{"-C", dir, "-c", "core.hooksPath=" + os.DevNull}, args...)...)
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
}

func hookRun(t *testing.T, ev any) string {
	t.Helper()
	in, err := json.Marshal(ev)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	root := NewRoot(Deps{})
	root.SetArgs([]string{"hook"})
	root.SetIn(bytes.NewReader(in))
	root.SetOut(&out)
	root.SetErr(&out)
	if err := root.Execute(); err != nil {
		t.Fatalf("hook: %v", err)
	}
	return out.String()
}

func bashEvent(cwd, command string) map[string]any {
	return map[string]any{
		"tool_name": "Bash", "cwd": cwd, "hook_event_name": "PreToolUse",
		"tool_input": map[string]any{"command": command},
	}
}

func TestHookRefusesWithDecision(t *testing.T) {
	out := hookRun(t, bashEvent(t.TempDir(), "go test ./..."))
	var got struct {
		H hookDecision `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("output %q: %v", out, err)
	}
	if got.H.HookEventName != "PreToolUse" || got.H.PermissionDecision != "deny" ||
		!strings.Contains(got.H.PermissionDecisionReason, "offload test ./...") {
		t.Fatalf("decision = %+v", got.H)
	}
}

func TestHookAllows(t *testing.T) {
	for name, ev := range map[string]any{
		"light":     bashEvent(t.TempDir(), "go test -run TestX ."),
		"not bash":  map[string]any{"tool_name": "Read", "tool_input": map[string]any{"command": "go test ./..."}},
		"no input":  map[string]any{"tool_name": "Bash"},
		"remote":    bashEvent("", "offload test ./..."),
		"no module": bashEvent("", "go vet ."),
	} {
		if out := hookRun(t, ev); out != "" {
			t.Errorf("%s: output %q, want none (allowed)", name, out)
		}
	}
}

func TestHookUnreadableEventIsAllowed(t *testing.T) {
	var out bytes.Buffer
	root := NewRoot(Deps{})
	root.SetArgs([]string{"hook"})
	root.SetIn(strings.NewReader("{not json"))
	root.SetOut(&out)
	if err := root.Execute(); err != nil || out.Len() != 0 {
		t.Fatalf("err %v, output %q; want allowed in silence", err, out.String())
	}
}

// An event that decodes only in part is unreadable too: encoding/json fills
// the fields it could before reporting the mistyped one, and a gate must not
// judge a half-read event.
func TestHookPartlyDecodedEventIsAllowed(t *testing.T) {
	var out bytes.Buffer
	root := NewRoot(Deps{})
	root.SetArgs([]string{"hook"})
	root.SetIn(strings.NewReader(`{"tool_name":"Bash","tool_input":{"command":"go test ./..."},"cwd":5}`))
	root.SetOut(&out)
	if err := root.Execute(); err != nil || out.Len() != 0 {
		t.Fatalf("err %v, output %q; want allowed in silence", err, out.String())
	}
}

// waiver("") must not fall back to the hook process's own directory.
func TestWaiverEmptyDirIsNotTheProcessDir(t *testing.T) {
	mod := t.TempDir()
	for name, body := range map[string]string{"go.mod": "module x\n", WaiverFile: "needs macOS\n"} {
		if err := os.WriteFile(filepath.Join(mod, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gitCommit(t, mod)
	t.Chdir(mod)
	if w := waiver("."); w == "" {
		t.Fatal(`waiver(".") found nothing in a waived module`)
	}
	if w := waiver(""); w != "" {
		t.Fatalf(`waiver("") = %q, want none`, w)
	}
}

func TestHookWaiver(t *testing.T) {
	mod := t.TempDir()
	sub := filepath.Join(mod, "a", "b")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(mod, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module x\n")

	if out := hookRun(t, bashEvent(sub, "go test ./...")); out == "" {
		t.Fatal("module without waiver: allowed, want refused")
	}
	write(WaiverFile, "")
	gitCommit(t, mod)
	if out := hookRun(t, bashEvent(sub, "go test ./...")); out == "" {
		t.Fatal("empty committed waiver: allowed, want refused (the reason is the waiver)")
	}
	write(WaiverFile, "cgo on AppKit: needs macOS\n")
	if out := hookRun(t, bashEvent(sub, "go test ./...")); out == "" {
		t.Fatal("waiver written but not committed: allowed, want refused")
	}
	gitCommit(t, mod)
	if out := hookRun(t, bashEvent(sub, "go test ./...")); out != "" {
		t.Fatalf("waived module: refused %q", out)
	}
	write(WaiverFile, "edited by the session it excuses\n")
	if out := hookRun(t, bashEvent(sub, "go test ./...")); out == "" {
		t.Fatal("committed waiver edited in the working copy: allowed, want refused")
	}
	write(WaiverFile, "cgo on AppKit: needs macOS\n")

	// A waiver above the module root belongs to another module.
	inner := filepath.Join(mod, "inner")
	if err := os.MkdirAll(inner, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(inner, "go.mod"), []byte("module y\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out := hookRun(t, bashEvent(inner, "go test ./...")); out == "" {
		t.Fatal("nested module: inherited its parent's waiver")
	}
}

func TestWaiverOutsideAnyModule(t *testing.T) {
	if w := waiver(t.TempDir()); w != "" {
		t.Fatalf("waiver = %q, want none", w)
	}
	if w := waiver(""); w != "" {
		t.Fatalf("waiver(\"\") = %q", w)
	}
}
