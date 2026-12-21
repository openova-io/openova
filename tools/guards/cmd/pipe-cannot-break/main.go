// Command pipe-cannot-break keeps a test from reading text through a pipe that
// breaks when the reader stops early.
//
// A test that runs under `set -o pipefail` and pipes a command or a shell
// variable into a reader that stops before the end of its input,
//
//	echo "$out" | awk '/smtp-host: /{print $2; exit}'
//	yq -r '.spec.postBuild.substituteFrom[].name' "${KS}" | grep -qx 'sovereign-variables'
//
// fails once the text is larger than the pipe's buffer (64 KiB): the reader
// has gone, the writer's next write gets EPIPE (`echo: write error: Broken
// pipe` and status 1 where SIGPIPE is ignored, as on a GitHub runner; status
// 141 where it is not), and pipefail makes that the status of the pipeline
// although the reader found what it looked for. A render only grows, so such a
// test passes until a change of its chart pushes the text past the buffer, and
// from then on the chart cannot publish: bp-stalwart-sovereign, 19 November
// 2026, release runs 44598516820 and 44622665054.
//
// The text does not have to pass the pipe's buffer. A writer that writes in
// more than one call (bash writes a variable to a pipe 4 KiB at a time; awk
// and grep buffer their output the same way) loses a race whenever the reader
// stops between two of its writes: the umbrella chart's allow-list test piped
// a 4.5 KiB slice of a 12 KiB render into grep -q and failed 8 times in 1000
// on a host with SIGPIPE ignored, and on GitHub's runner now and then on
// changes that did not touch it (19 and 20 November 2026). A command writes the
// same way: yq, helm and kubectl (Go, an unbuffered standard output) write
// every item in its own call, and the cutover chart's org-tenants-retired.sh
// failed about 1 run in 20 on main at its yq | grep -qx.
//
// It reads the files Git lists (tracked, and new files Git does not ignore):
//
//   - the shell scripts (.sh) under the tests/ folder of a chart
//     (platform/<x>/chart/tests/, products/<x>/chart/tests/,
//     products/<x>/charts/<y>/tests/), under scripts/tests/ and under tests/,
//     when the script sets pipefail;
//   - the run: blocks of the workflows (.github/workflows/) and of the
//     composite actions (.github/actions/<x>/action.yaml), when the block
//     sets pipefail or runs under `shell: bash` (the step's, else the job's or
//     the workflow's defaults.run.shell): GitHub runs that one as
//     `bash --noprofile --norc -eo pipefail {0}`. A step without a shell runs
//     as `bash -e {0}`, without pipefail;
//
// and fails on a pipe whose writer can be cut off into
//
//	awk-exit  awk whose program has an exit outside its END block
//	head      head, but not head with a negative count (-n -K, -c -K): that
//	          one reads to the end
//	sed-q     sed whose script has a q or Q command
//	grep-q    grep (egrep, fgrep) with -q, --quiet or --silent: it exits at
//	          its first match
//	grep-m    grep with -m N or --max-count: it stops after N
//	grep-l    grep with -l, -L, --files-with-matches or --files-without-match:
//	          it stops at its first match
//
// A writer is every stage before such a reader, a filter between included
// (`echo "$out" | grep -A1 X | head -5` judges grep -A1 as head's writer), a
// command, a loop (`done | head`), a group (`{ ...; } | head`) or a subshell,
// except echo or printf of a constant (`printf 'a\nb\n' | grep -q a`): no $ and
// no backtick in its words, written in one call that cannot grow. A grep that
// reads to the end is not an early reader: -c, -v, -A, -o, and a plain grep
// whose output goes to /dev/null (GNU grep 3.7 was measured to read that one to
// the end).
// An option is read the way grep reads it: clusters (-Eq, -m1), the argument
// of -e, -f, -m, -A, -B, -C, -d, -D and of the long options that take one,
// an option after the pattern, nothing after --.
//
// The repaired form takes the output first and gives the reader the text as a
// here-string. Bash writes the whole text before the reader runs (into a pipe
// when it fits the pipe's buffer, as bash 5.1 and later do, else into a
// temporary file), so there is no writer left that can be cut off:
//
//	awk '/smtp-host: /{print $2; exit}' <<<"$out"
//	names="$(yq -r '.spec.postBuild.substituteFrom[].name' "${KS}")"
//	grep -qx 'sovereign-variables' <<<"$names"
//
// A reader that reads the whole stream is the other form: `grep x >/dev/null`
// in place of `grep -q x`.
//
// A finding in a file that a story in progress owns is held in
// scripts/baselines/pipe-cannot-break.json: per file and rule, the number of
// findings allowed, the owner (an issue) and the reason. More findings than
// allowed fail as findings. Fewer fail too, with a line that names the count
// to lower the entry to: the change that repairs a pipe lowers the entry, so
// the room it frees is not taken by a new pipe. The baseline only falls: a
// file that is repaired leaves it.
//
// The shell is read by a small lexer: quotes, $( ), ` `, ${ }, $(( )),
// here-documents (their bodies are text, not commands), comments, a backslash
// at the end of a line, and a line that ends in a pipe. A command ends at |,
// ;, &, &&, ||, a newline, a { or } that stands alone, or a ) outside a
// substitution (the end of a case pattern).
//
// Known limits, what it does NOT cover (review holds them):
//   - other readers that stop early: `read` (`... | read -r x`), a `while read`
//     loop with break, a reader in a program file (`awk -f prog.awk`).
//   - a file without pipefail: the status of its pipe is the last reader's. A
//     library a script sources is judged by its own set line.
//   - a q in a sed script that is not the command (`s/a q;/b/`) is read as
//     the command; an `exit` in an awk string is read as the statement; the
//     patterns of a case (`head|grep)`) are read as a pipe.
//   - a long option of grep abbreviated (`--qui`), and an option or its
//     argument built by an expansion (`grep $flags x`).
//   - the run: blocks are read line by line, not by a YAML parser: a block
//     scalar (|, >) or a plain value on the run: line.
//
// Usage, from tools/guards:
//
//	go run ./cmd/pipe-cannot-break   exit 1 on a finding, 2 when it cannot read
//	                                 the tree or the baseline
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"regexp"
	"strings"
)

var (
	// A shell script of the tests: of a chart, under scripts/tests/ or tests/.
	testScript = regexp.MustCompile(`^((platform/[^/]+/chart|products/[^/]+/chart|products/[^/]+/charts/[^/]+)/tests|scripts/tests|tests)/.+\.sh$`)
	// A workflow or a composite action: its run: blocks are shell.
	workflow = regexp.MustCompile(`^\.github/(workflows/[^/]+|actions/[^/]+/action)\.ya?ml$`)
	// A set line that turns pipefail on: set -euo pipefail, set -o pipefail.
	pipefail = regexp.MustCompile(`(?m)^[ \t]*set[ \t][^#\n]*\bpipefail\b`)
	// An expansion of a shell variable: $x, ${x}, ${#x}, $1, $@.
	variable = regexp.MustCompile(`\$(\{[#!]?)?([A-Za-z_][A-Za-z0-9_]*|[0-9@*])`)
	endBlock = regexp.MustCompile(`\bEND[ \t\n]*\{`)
	awkExit  = regexp.MustCompile(`\bexit\b`)
	// A q or Q command of sed: after the start, a separator, an address
	// (a line number, $ or the / that closes a pattern); before the end, a
	// separator or an exit code.
	sedQuit = regexp.MustCompile(`(^|[\s;{}'"0-9$/])[qQ][0-9]*(\s|[;}'"]|$)`)
	// The words before a command that are not the command.
	keywords = map[string]bool{"!": true, "if": true, "then": true, "elif": true, "else": true, "while": true, "until": true, "do": true, "time": true, "{": true}
)

type finding struct {
	Rule string
	Line int
	Text string
}

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func run(args []string, out, errw io.Writer) int {
	flags := flag.NewFlagSet("pipe-cannot-break", flag.ContinueOnError)
	flags.SetOutput(errw)
	root := flags.String("root", "", "the repository root (default: the top of the Git tree of the working folder)")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *root == "" {
		top, err := git(".", "rev-parse", "--show-toplevel")
		if err != nil {
			say(errw, "pipe-cannot-break: cannot find the repository root: %v\n", err)
			return 2
		}
		*root = strings.TrimSpace(top)
	}
	listed, err := git(*root, "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	if err != nil {
		say(errw, "pipe-cannot-break: cannot list the files: %v\n", err)
		return 2
	}
	tree := os.DirFS(*root)
	entries, err := readBaseline(tree)
	if err != nil {
		say(errw, "pipe-cannot-break: %s: %v\n", baselinePath, err)
		return 2
	}
	read, bad, held := 0, 0, 0
	found := map[key][]finding{}
	var order []key
	for _, p := range strings.Split(listed, "\x00") {
		if !inScope(p) {
			continue
		}
		b, err := fs.ReadFile(tree, p)
		if errors.Is(err, fs.ErrNotExist) {
			continue // deleted in the working tree
		}
		if err != nil {
			say(errw, "pipe-cannot-break: %v\n", err)
			return 2
		}
		read++
		judge := scan
		if workflow.MatchString(p) {
			judge = scanWorkflow
		}
		for _, f := range judge(string(b)) {
			k := key{p, f.Rule}
			if found[k] == nil {
				order = append(order, k)
			}
			found[k] = append(found[k], f)
		}
	}
	if read == 0 {
		say(errw, "pipe-cannot-break: no test script and no workflow was read: nothing was measured\n")
		return 2
	}
	allowed := map[key]allowance{}
	for _, a := range entries {
		allowed[key{a.Path, a.Rule}] = a
	}
	for _, k := range order {
		got, a := found[k], allowed[k]
		if a.Count >= len(got) {
			held += len(got)
			for _, f := range got {
				say(out, "HELD %s %s:%d: %s (owner %s)\n", f.Rule, k.path, f.Line, f.Text, a.Owner)
			}
			continue
		}
		for _, f := range got {
			bad++
			say(out, "FAIL %s %s:%d: %s\n", f.Rule, k.path, f.Line, f.Text)
		}
		if a.Count > 0 {
			say(out, "  %s allows %d %s findings in %s (owner %s); there are %d\n", baselinePath, a.Count, k.rule, k.path, a.Owner, len(got))
		}
	}
	stale := 0
	for _, a := range entries {
		if n := len(found[key{a.Path, a.Rule}]); n < a.Count {
			stale++
			say(out, "FAIL baseline %s allows %d %s findings in %s, there are %d: lower the count to %d in this change (drop the entry at 0), the baseline only falls\n", baselinePath, a.Count, a.Rule, a.Path, n, n)
		}
	}
	if bad > 0 {
		say(out, "pipe-cannot-break: %d findings in %d files read. Take the output first and give the reader the text as a here-string (out=\"$(cmd)\"; grep -q x <<<\"$out\"), or let the reader read the whole stream (grep x >/dev/null): bash writes the whole text before the reader runs, so no writer is cut off when the reader stops early, and pipefail cannot turn a found match into a failure.\n", bad, read)
	}
	if stale > 0 {
		say(out, "pipe-cannot-break: %d baseline entries allow more findings than there are; a new pipe would take the room, so they fail until lowered\n", stale)
	}
	if bad > 0 || stale > 0 {
		return 1
	}
	say(out, "pipe-cannot-break: OK, %d test scripts and workflows read, none pipes a command or a shell variable into awk with exit, head, sed with q or grep with -q, -m or -l under pipefail (%d held by %s)\n", read, held, baselinePath)
	return 0
}

// inScope says whether the guard reads the file at p.
func inScope(p string) bool { return testScript.MatchString(p) || workflow.MatchString(p) }

const baselinePath = "scripts/baselines/pipe-cannot-break.json"

type key struct{ path, rule string }

// allowance is one entry of the baseline: the findings of one rule in one file
// that a story in progress owns.
type allowance struct {
	Path   string `json:"path"`
	Rule   string `json:"rule"`
	Count  int    `json:"count"`
	Owner  string `json:"owner"`
	Reason string `json:"reason"`
}

var rules = map[string]bool{"awk-exit": true, "head": true, "sed-q": true, "grep-q": true, "grep-m": true, "grep-l": true}

// readBaseline reads the baseline of the tree; a tree without one allows
// nothing.
func readBaseline(tree fs.FS) ([]allowance, error) {
	b, err := fs.ReadFile(tree, baselinePath)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var doc struct {
		Allow []allowance `json:"allow"`
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil {
		return nil, err
	}
	seen := map[key]bool{}
	for i, a := range doc.Allow {
		switch {
		case !inScope(a.Path):
			return nil, fmt.Errorf("entry %d: %q is not a test script or a workflow this guard reads", i, a.Path)
		case !rules[a.Rule]:
			return nil, fmt.Errorf("entry %d: %q is not a rule of this guard", i, a.Rule)
		case a.Count < 1:
			return nil, fmt.Errorf("entry %d: count %d, want at least 1", i, a.Count)
		case strings.TrimSpace(a.Owner) == "" || strings.TrimSpace(a.Reason) == "":
			return nil, fmt.Errorf("entry %d: an entry names its owner and its reason", i)
		}
		k := key{a.Path, a.Rule}
		if seen[k] {
			return nil, fmt.Errorf("entry %d: %s %s is listed twice", i, a.Path, a.Rule)
		}
		seen[k] = true
	}
	return doc.Allow, nil
}

func say(w io.Writer, format string, args ...any) {
	_, _ = fmt.Fprintf(w, format, args...)
}

func git(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	b, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return string(b), nil
}

// scan returns the pipes of one script whose writer can be cut off by a reader
// that stops early. A script without pipefail has none.
func scan(text string) []finding {
	if !pipefail.MatchString(text) {
		return nil
	}
	return pipes(text)
}

// pipes returns the pipes of a shell text whose writer can be cut off by a
// reader that stops early, pipefail taken as on.
func pipes(text string) []finding {
	l := &lexer{src: text}
	l.code(0)
	var out []finding
	for _, p := range l.pairs {
		if constant(p.writer) {
			continue
		}
		if rule := earlyReader(p.reader); rule != "" {
			line := 1 + strings.Count(text[:p.at], "\n")
			out = append(out, finding{rule, line, compact(p.writer) + " | " + compact(p.reader)})
		}
	}
	return out
}

// scanWorkflow returns the findings of the run: blocks of a workflow or a
// composite action that run under pipefail, at their lines in the file.
func scanWorkflow(doc string) []finding {
	var out []finding
	for _, b := range runBlocks(doc) {
		if !bashPipefail(b.shell) && !pipefail.MatchString(b.text) {
			continue
		}
		for _, f := range pipes(b.text) {
			f.Line += b.line - 1
			out = append(out, f)
		}
	}
	return out
}

// bashPipefail says whether a step's shell: turns pipefail on. GitHub runs
// `shell: bash` as `bash --noprofile --norc -eo pipefail {0}`; a custom shell
// says it itself.
func bashPipefail(shell string) bool {
	return shell == "bash" || pipefailWord.MatchString(shell)
}

var pipefailWord = regexp.MustCompile(`\bpipefail\b`)

// block is one run: block: its text, the line of its first line in the file,
// and the shell it runs under ("" for the default).
type block struct {
	text, shell string
	line        int
}

// yamlLine is one line of a YAML document: its indent and its text after the
// indent, a "- " of a sequence item counted as indent.
type yamlLine struct {
	indent int
	text   string
	blank  bool
}

func yamlLines(doc string) []yamlLine {
	raw := strings.Split(doc, "\n")
	out := make([]yamlLine, len(raw))
	for i, r := range raw {
		t := strings.TrimRight(r, " \t\r")
		s := strings.TrimLeft(t, " ")
		out[i] = yamlLine{indent: len(t) - len(s), text: s, blank: s == "" || strings.HasPrefix(s, "#")}
	}
	return out
}

// key returns the key column and the text of a line, past a "- ".
func (y yamlLine) key() (int, string) {
	if strings.HasPrefix(y.text, "- ") {
		s := strings.TrimLeft(y.text[2:], " ")
		return y.indent + len(y.text) - len(s), s
	}
	return y.indent, y.text
}

// runBlocks reads the run: blocks of a workflow or a composite action line by
// line, with the shell each runs under.
func runBlocks(doc string) []block {
	ls := yamlLines(doc)
	raw := strings.Split(doc, "\n")
	defaults := shellDefaults(ls)
	var out []block
	for i, l := range ls {
		if l.blank {
			continue
		}
		col, text := l.key()
		v, ok := value(text, "run")
		if !ok {
			continue
		}
		b := block{shell: stepShell(ls, i, col)}
		if b.shell == "" {
			b.shell = defaultShell(defaults, i)
		}
		if v != "" && v[0] != '|' && v[0] != '>' {
			b.text, b.line = inline(v), i+1
			out = append(out, b)
			continue
		}
		end, indent := i+1, -1
		for ; end < len(ls); end++ {
			if ls[end].text == "" {
				continue
			}
			if ls[end].indent <= col {
				break
			}
			if indent < 0 {
				indent, b.line = ls[end].indent, end+1
			}
		}
		if indent < 0 {
			continue
		}
		var body []string
		for j := b.line - 1; j < end; j++ {
			r := strings.TrimRight(raw[j], "\r")
			if len(r) >= indent {
				r = r[indent:]
			} else {
				r = strings.TrimLeft(r, " ")
			}
			body = append(body, r)
		}
		b.text = strings.Join(body, "\n")
		out = append(out, b)
	}
	return out
}

// value returns the value of a `name:` line.
func value(text, name string) (string, bool) {
	rest, ok := strings.CutPrefix(text, name+":")
	if !ok || (rest != "" && rest[0] != ' ' && rest[0] != '\t') {
		return "", false
	}
	return strings.TrimSpace(rest), true
}

// inline reads a run: value given on its own line: plain, '...' or "...".
func inline(v string) string {
	switch {
	case len(v) >= 2 && v[0] == '\'' && v[len(v)-1] == '\'':
		return strings.ReplaceAll(v[1:len(v)-1], "''", "'")
	case len(v) >= 2 && v[0] == '"' && v[len(v)-1] == '"':
		return strings.NewReplacer(`\"`, `"`, `\\`, `\`).Replace(v[1 : len(v)-1])
	}
	if i := strings.Index(v, " #"); i >= 0 {
		v = v[:i]
	}
	return v
}

// shellValue reads the value of a shell: key without its quotes or comment.
func shellValue(v string) string {
	if len(v) >= 2 && (v[0] == '\'' || v[0] == '"') && v[len(v)-1] == v[0] {
		return v[1 : len(v)-1]
	}
	return inline(v)
}

// stepShell returns the shell: of the step whose run: key is on line i at
// column col: a key at the same column of the same item.
func stepShell(ls []yamlLine, i, col int) string {
	at := func(j int) (string, bool) {
		c, t := ls[j].key()
		if c != col {
			return "", false
		}
		v, ok := value(t, "shell")
		return shellValue(v), ok
	}
	if !strings.HasPrefix(ls[i].text, "- ") {
		for j := i - 1; j >= 0; j-- {
			if ls[j].blank || ls[j].indent > col {
				continue
			}
			if s, ok := at(j); ok {
				return s
			}
			if ls[j].indent < col {
				break // the "- " of the item, or the parent
			}
		}
	}
	for j := i + 1; j < len(ls); j++ {
		if ls[j].blank || ls[j].indent > col {
			continue
		}
		if ls[j].indent < col || strings.HasPrefix(ls[j].text, "- ") {
			break
		}
		if s, ok := at(j); ok {
			return s
		}
	}
	return ""
}

// scoped is one defaults.run.shell: the shell and the lines it covers, the
// mapping that holds the defaults: key.
type scoped struct {
	shell      string
	from, to   int
	indentOfIt int
}

func shellDefaults(ls []yamlLine) []scoped {
	var out []scoped
	for i, l := range ls {
		if l.blank {
			continue
		}
		col, text := l.key()
		if v, ok := value(text, "defaults"); !ok || v != "" {
			continue
		}
		var shell string
		runCol := -1
		for j := i + 1; j < len(ls); j++ {
			if ls[j].blank {
				continue
			}
			c, t := ls[j].key()
			if ls[j].indent <= col {
				break
			}
			if v, ok := value(t, "run"); ok && v == "" && runCol < 0 {
				runCol = c
				continue
			}
			if v, ok := value(t, "shell"); ok && runCol >= 0 && c > runCol {
				shell = shellValue(v)
				break
			}
		}
		if shell == "" {
			continue
		}
		from, to := 0, len(ls)
		if col > 0 {
			for j := i - 1; j >= 0; j-- {
				if !ls[j].blank && ls[j].indent < col {
					from = j
					break
				}
			}
			for j := i + 1; j < len(ls); j++ {
				if !ls[j].blank && ls[j].indent < col {
					to = j
					break
				}
			}
		}
		out = append(out, scoped{shell, from, to, col})
	}
	return out
}

// defaultShell returns the defaults.run.shell that covers line i, the
// innermost one (a job's over the workflow's).
func defaultShell(ds []scoped, i int) string {
	shell, depth := "", -1
	for _, d := range ds {
		if i > d.from && i < d.to && d.indentOfIt > depth {
			shell, depth = d.shell, d.indentOfIt
		}
	}
	return shell
}

// command returns the name of the command of one stage of a pipe and the rest
// of the stage.
func command(stage string) (name, rest string) {
	s := strings.TrimSpace(stage)
	for {
		w, r := s, ""
		if i := strings.IndexAny(s, " \t\n"); i >= 0 {
			w, r = s[:i], s[i:]
		}
		if keywords[w] {
			s = strings.TrimSpace(r)
			continue
		}
		return path.Base(w), r
	}
}

// constant says whether a writer is echo or printf of a constant: no
// expansion in its words, written in one call that cannot grow. Every other
// stage writes what it reads or computes and can be cut off.
func constant(stage string) bool {
	s := strings.TrimSpace(stage)
	if strings.HasPrefix(s, "{") || strings.HasPrefix(s, "(") {
		return false // a group or a subshell writes more than once
	}
	name, rest := command(s)
	return (name == "echo" || name == "printf") && !variable.MatchString(rest) && !strings.ContainsAny(rest, "$`")
}

func earlyReader(stage string) string {
	name, rest := command(stage)
	switch name {
	case "head":
		if !headToTheEnd(words(rest)) {
			return "head"
		}
	case "awk", "gawk", "mawk", "nawk":
		if awkExit.MatchString(withoutEnd(rest)) {
			return "awk-exit"
		}
	case "sed", "gsed":
		if sedQuit.MatchString(rest) {
			return "sed-q"
		}
	case "grep", "egrep", "fgrep":
		return grepEarly(words(rest))
	}
	return ""
}

// grepEarly reads the options of grep and names the one that makes it stop
// before the end of its input: -q first (it overrides -l and -m), then -m,
// then -l or -L.
func grepEarly(args []string) string {
	var q, m, l bool
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			break
		}
		if strings.HasPrefix(a, "--") {
			name, _, hasValue := strings.Cut(a[2:], "=")
			switch name {
			case "quiet", "silent":
				q = true
			case "max-count":
				m = true
			case "files-with-matches", "files-without-match":
				l = true
			}
			if !hasValue && grepLongWithArg[name] {
				i++
			}
			continue
		}
		if len(a) < 2 || a[0] != '-' {
			continue // the pattern, a file, or a redirection
		}
		for j := 1; j < len(a); j++ {
			c := a[j]
			switch c {
			case 'q':
				q = true
			case 'l', 'L':
				l = true
			case 'm':
				m = true
			}
			if strings.IndexByte("efmABCdD", c) >= 0 {
				if j == len(a)-1 {
					i++ // the argument is the next word
				}
				break // the rest of the word is the argument
			}
		}
	}
	switch {
	case q:
		return "grep-q"
	case m:
		return "grep-m"
	case l:
		return "grep-l"
	}
	return ""
}

// headToTheEnd says whether head reads its whole input: a negative count
// (-n -K, -n-K, --lines=-K, -c -K, --bytes=-K) prints all but the last K and
// reads to the end.
func headToTheEnd(args []string) bool {
	for i := 0; i < len(args); i++ {
		a := args[i]
		var count string
		switch {
		case a == "-n" || a == "-c" || a == "--lines" || a == "--bytes":
			if i+1 < len(args) {
				count = args[i+1]
			}
			i++
		case strings.HasPrefix(a, "--lines=") || strings.HasPrefix(a, "--bytes="):
			_, count, _ = strings.Cut(a, "=")
		case len(a) > 2 && (strings.HasPrefix(a, "-n") || strings.HasPrefix(a, "-c")):
			count = a[2:]
		}
		if strings.HasPrefix(count, "-") {
			return true
		}
	}
	return false
}

// The long options of GNU grep that take an argument, as the next word when
// it is not given with =.
var grepLongWithArg = map[string]bool{
	"regexp": true, "file": true, "max-count": true, "after-context": true, "before-context": true,
	"context": true, "label": true, "include": true, "exclude": true, "exclude-from": true,
	"exclude-dir": true, "binary-files": true, "devices": true, "directories": true, "group-separator": true,
}

// words splits the rest of one command into its words as the shell does for
// quotes: a quoted part loses its quotes, a backslash keeps the next byte.
// An expansion stays as written.
func words(s string) []string {
	var out []string
	var w strings.Builder
	in := false
	flush := func() {
		if in {
			out = append(out, w.String())
			w.Reset()
			in = false
		}
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n':
			flush()
		case c == '\\' && i+1 < len(s):
			i++
			if s[i] != '\n' {
				w.WriteByte(s[i])
				in = true
			}
		case c == '\'':
			j := strings.IndexByte(s[i+1:], c)
			if j < 0 {
				j = len(s) - i - 1
			}
			w.WriteString(s[i+1 : i+1+j])
			in = true
			i += j + 1
		case c == '"':
			in = true
			for i++; i < len(s) && s[i] != '"'; i++ {
				if s[i] == '\\' && i+1 < len(s) && strings.IndexByte("\"\\$`", s[i+1]) >= 0 {
					i++
				}
				w.WriteByte(s[i])
			}
		default:
			w.WriteByte(c)
			in = true
		}
	}
	flush()
	return out
}

// withoutEnd removes the END blocks of an awk program: an exit there runs after
// the last line was read, so the writer has finished.
func withoutEnd(prog string) string {
	for {
		m := endBlock.FindStringIndex(prog)
		if m == nil {
			return prog
		}
		depth, j := 0, m[1]-1
		for ; j < len(prog); j++ {
			if prog[j] == '{' {
				depth++
			} else if prog[j] == '}' {
				depth--
				if depth == 0 {
					break
				}
			}
		}
		if j >= len(prog) {
			return prog[:m[0]]
		}
		prog = prog[:m[0]] + prog[j+1:]
	}
}

func compact(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 120 {
		s = s[:117] + "..."
	}
	return s
}

// pair is one pipe: the stage that writes and the stage that reads, and the
// offset of the reader in the text.
type pair struct {
	writer, reader string
	at             int
}

type heredoc struct {
	word string
	tabs bool
}

type lexer struct {
	src     string
	i       int
	pending []heredoc // here-documents whose bodies start after the next newline
	pairs   []pair
}

func (l *lexer) peek(k int) byte {
	if l.i+k < len(l.src) {
		return l.src[l.i+k]
	}
	return 0
}

func (l *lexer) wordStart() bool {
	return l.i == 0 || strings.IndexByte(" \t\n;|&(){}`", l.src[l.i-1]) >= 0
}

// code reads commands up to closer (the ) or ` that ends a substitution or a
// subshell; 0 for the end of the text) and records every pipe of its level.
func (l *lexer) code(closer byte) {
	start, prev, sep := l.i, "", ""
	// the { groups open at this level: where each began, and the stage and
	// separator before it
	type group struct {
		start     int
		prev, sep string
	}
	var groups []group
	// cut ends the command that began at start where the separator s begins.
	cut := func(end int, s string) {
		text := strings.TrimSpace(l.src[start:end])
		switch {
		case text != "":
			if sep == "|" && prev != "" {
				l.pairs = append(l.pairs, pair{prev, text, start + strings.Index(l.src[start:end], text)})
			}
			prev, sep = text, s
		case s == "\n" && (sep == "|" || sep == "&&" || sep == "||"):
			// a line that ends in a pipe, && or || goes on on the next line
		default:
			prev, sep = "", s
		}
	}
	for l.i < len(l.src) {
		c := l.src[l.i]
		switch {
		case c == '\\':
			l.i += 2
		case c == '\'':
			l.single()
		case c == '"':
			l.i++
			l.double()
		case c == '$' && l.peek(1) == '\'':
			l.i++
			l.ansi()
		case c == '$' && l.peek(1) == '(' && l.peek(2) == '(':
			l.arith()
		case c == '$' && l.peek(1) == '(':
			l.i += 2
			l.code(')')
		case c == '$' && l.peek(1) == '{':
			l.braces()
		case c == closer:
			cut(l.i, "end")
			l.i++
			return
		case c == '`':
			l.i++
			l.code('`')
		case c == '(':
			l.i++
			l.code(')')
		case c == '#' && l.wordStart():
			for l.i < len(l.src) && l.src[l.i] != '\n' {
				l.i++
			}
		case c == '<' && strings.HasPrefix(l.src[l.i:], "<<<"):
			l.i += 3
		case c == '<' && l.peek(1) == '<':
			l.heredoc()
		case c == '\n':
			cut(l.i, "\n")
			l.i++
			l.bodies()
			start = l.i
		case c == '|' && l.peek(1) == '|':
			cut(l.i, "||")
			l.i += 2
			start = l.i
		case c == '|':
			cut(l.i, "|")
			l.i++
			if l.peek(0) == '&' {
				l.i++
			}
			start = l.i
		case c == '&' && l.peek(1) == '&':
			cut(l.i, "&&")
			l.i += 2
			start = l.i
		case c == '&' && (l.peek(1) == '>' || (l.i > 0 && strings.IndexByte("<>", l.src[l.i-1]) >= 0)):
			l.i++ // a redirection: >&2, 2>&1, &>file
		case c == '&', c == ';', c == ')':
			cut(l.i, string(c))
			l.i++
			start = l.i
		case c == '{' && l.wordStart() && (l.peek(1) == 0 || strings.IndexByte(" \t\n;)|&", l.peek(1)) >= 0):
			groups = append(groups, group{l.i, prev, sep})
			cut(l.i, "{")
			l.i++
			start = l.i
		case c == '}' && l.wordStart() && (l.peek(1) == 0 || strings.IndexByte(" \t\n;)|&", l.peek(1)) >= 0):
			cut(l.i, "}")
			l.i++
			start = l.i
			if n := len(groups); n > 0 {
				// the group is one stage of the pipe it stands in:
				// `{ ...; } | head`, `x | { head -1; }`
				g := groups[n-1]
				groups = groups[:n-1]
				start, prev, sep = g.start, g.prev, g.sep
			}
		default:
			l.i++
		}
	}
	cut(len(l.src), "end")
}

func (l *lexer) single() {
	j := strings.IndexByte(l.src[l.i+1:], '\'')
	if j < 0 {
		l.i = len(l.src)
		return
	}
	l.i += j + 2
}

func (l *lexer) double() {
	for l.i < len(l.src) {
		c := l.src[l.i]
		switch {
		case c == '\\':
			l.i += 2
		case c == '"':
			l.i++
			return
		case c == '$' && l.peek(1) == '(' && l.peek(2) == '(':
			l.arith()
		case c == '$' && l.peek(1) == '(':
			l.i += 2
			l.code(')')
		case c == '$' && l.peek(1) == '{':
			l.braces()
		case c == '`':
			l.i++
			l.code('`')
		default:
			l.i++
		}
	}
}

// ansi reads a $'...' string from its opening quote.
func (l *lexer) ansi() {
	for l.i++; l.i < len(l.src); l.i++ {
		switch l.src[l.i] {
		case '\\':
			l.i++
		case '\'':
			l.i++
			return
		}
	}
}

func (l *lexer) arith() {
	depth := 2
	for l.i += 3; l.i < len(l.src); l.i++ {
		switch l.src[l.i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				l.i++
				return
			}
		}
	}
}

func (l *lexer) braces() {
	depth := 1
	for l.i += 2; l.i < len(l.src); {
		c := l.src[l.i]
		switch {
		case c == '\\':
			l.i += 2
		case c == '\'':
			l.single()
		case c == '"':
			l.i++
			l.double()
		case c == '$' && l.peek(1) == '(':
			l.i += 2
			l.code(')')
		case c == '{':
			depth++
			l.i++
		case c == '}':
			depth--
			l.i++
			if depth == 0 {
				return
			}
		default:
			l.i++
		}
	}
}

// heredoc reads the word of a here-document (<<WORD, <<-'WORD', <<"WORD");
// its body is skipped after the next newline.
func (l *lexer) heredoc() {
	l.i += 2
	h := heredoc{}
	if l.peek(0) == '-' {
		h.tabs = true
		l.i++
	}
	for l.i < len(l.src) && (l.src[l.i] == ' ' || l.src[l.i] == '\t') {
		l.i++
	}
	var w strings.Builder
	for l.i < len(l.src) && strings.IndexByte(" \t\n;|&<>()", l.src[l.i]) < 0 {
		c := l.src[l.i]
		switch c {
		case '\'', '"':
			j := strings.IndexByte(l.src[l.i+1:], c)
			if j < 0 {
				l.i = len(l.src)
				continue
			}
			w.WriteString(l.src[l.i+1 : l.i+1+j])
			l.i += j + 2
		case '\\':
			if l.i+1 < len(l.src) {
				w.WriteByte(l.src[l.i+1])
			}
			l.i += 2
		default:
			w.WriteByte(c)
			l.i++
		}
	}
	if w.Len() > 0 {
		h.word = w.String()
		l.pending = append(l.pending, h)
	}
}

// bodies skips the bodies of the here-documents opened on the line that just
// ended, each up to its closing word.
func (l *lexer) bodies() {
	for _, h := range l.pending {
		for l.i < len(l.src) {
			end := strings.IndexByte(l.src[l.i:], '\n')
			line := l.src[l.i:]
			if end >= 0 {
				line = l.src[l.i : l.i+end]
				l.i += end + 1
			} else {
				l.i = len(l.src)
			}
			if h.tabs {
				line = strings.TrimLeft(line, "\t")
			}
			if line == h.word {
				break
			}
		}
	}
	l.pending = nil
}
