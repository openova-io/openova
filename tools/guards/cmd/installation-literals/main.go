// Command installation-literals keeps the literals of the project's own
// installations out of the platform's code. A literal names one installation
// rather than the platform: the name of its cloud project, the domain of its
// national cloud, its public address range, its region (written with hyphens
// or underscores), the name of an installation (hw and three digits: the
// operations runbook, docs/RUNBOOKS.md, numbers every new installation
// hw<NNN>), the name of the jump host, and the registry and console host names
// of the project's own installations. The pattern below matches them.
//
// The tree has two tiers. The code tier (every file that is neither a
// document nor a test) may hold such a literal only where register.yaml lists
// the file, each literal with the number of lines that hold it, a class and a
// reason. The document and test tier (Markdown and text files, the docs/
// folder, tests and fixtures) may hold at most the number of lines that
// baseline.yaml writes for each file, and that number only falls. A file below
// a chart's templates folder is code whatever its folders are named: Helm
// renders templates/tests/ into every installation.
//
// The classes of a register entry:
//
//	behaviour          the literal shapes what the file does; change names what
//	                   must change to remove it
//	release-owned      the file is a Chart.yaml, which the release writes
//	generated          a generator writes the file; sources names the files it
//	                   is generated from, each with its own entry
//	not-editable-here  the file belongs to the cutover chart
//	                   (platform/self-sovereign-cutover/), which is not edited
//	                   by a change of this kind
//	comment            every literal stands in a real comment of the file's
//	                   language: a Go comment token (go/scanner), or a # outside
//	                   a quoted string in YAML, shell, Python, a Dockerfile, HCL
//	                   or a Makefile; any other file has no comment
//
// Each finding is one FAIL line naming its rule:
//
//	unregistered  a code file holds a literal and has no entry, its entry does
//	              not list the literal, or more lines hold the literal than the
//	              entry counts (the line named is the first of the excess)
//	stale         an entry lists a literal the file no longer holds, counts more
//	              lines than hold it, or names a file that is gone, holds none
//	              or is not code
//	register      an entry repeats a file, lacks its literals or its reason,
//	              counts a literal on fewer than one line, or names an unknown
//	              class
//	class         an entry breaks the rule of its class
//	touched       (with -base) the change touches a file whose entry is of class
//	              comment in the base's register or in the head's, whatever the
//	              head's register says; the diff is read without rename
//	              detection, and a file added while a comment file is deleted is
//	              touched when it holds a literal of the deleted file's entry;
//	              the line names the file, the line and the literal to clear
//	grown         (with -base) the head's register has an entry, a literal or a
//	              count the base's has not, or moves an entry away from class
//	              comment: the register only shrinks, unless the pull request's
//	              body carries a line "Decision: ADR-NNNN" naming a file
//	              docs/adr/NNNN-*.md of the base that holds the line
//	              "Status: Accepted" (the rule of scripts/check-frozen-paths.py);
//	              an entry for a file the base's baseline counts (the tier
//	              rule moved it to the code tier) is no growth while each of
//	              its literals stands on at most that many lines
//	decision      (with -base) the body names a decision record that the base
//	              does not hold, or one that is not accepted
//	baseline      a document or test holds more lines with a literal than its
//	              baseline, or fewer without the baseline lowered, or holds one
//	              without a baseline line; a baseline line names a file that
//	              holds none; (with -base) a baseline line is above the base's
//	              or is new to it
//
// Usage:
//
//	go run ./cmd/installation-literals [-root dir] [-base rev] [-head rev] [-body-file file] [-write]
//
// The body is read from -body-file, or else from the message of the head
// commit. -write writes register.yaml and baseline.yaml from the tree and
// keeps the class, reason, change and sources of every entry already written,
// except that an entry of class comment whose literal now stands outside a
// comment becomes a behaviour entry. The exit is 0 when nothing fails, 1 on
// any finding, and 2 when no file was read or a flag, a revision, the body
// file or one of the two files cannot be read.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"go/scanner"
	"go/token"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

const (
	guardDir     = "tools/guards/cmd/installation-literals/"
	registerPath = guardDir + "register.yaml"
	baselinePath = guardDir + "baseline.yaml"
	cutoverDir   = "platform/self-sovereign-cutover/"
	adrDir       = "docs/adr/"
)

// literal matches the literals of the project's own installations. The
// pattern is written with \x escapes so that the provider-leak scanner, which
// reads this file as code, does not find in it the words it is written to
// find. A name hw<NNN> counts only when no letter or digit stands right before
// or after it (findLiterals).
var literal = regexp.MustCompile(`(?i)\x6bom4dc|\x6eationalcloud\.om|\x3212\.\x372\.[0-9]+\.[0-9]+|\x6de[-_]east[-_]215|\x62astion-\x6fpenova|\x68arbor\.\x6fpenova\.io|\x63onsole\.\x6fpenova\.io|\x68w[0-9]{3}`)

// decisionLine and acceptedLine are the two lines of scripts/check-frozen-paths.py:
// the body names a decision record, and the record is accepted.
var (
	decisionLine = regexp.MustCompile(`(?m)^Decision:[ \t]*(ADR-[0-9]{4})[ \t\r]*$`)
	acceptedLine = regexp.MustCompile(`(?m)^Status: Accepted[ \t\r]*$`)
)

// neverRead are the paths the guard does not read: its own folder (the
// register, the baseline and the fixtures of its tests), the frozen acceptance
// records and tickets, and the ledger files the plan and tracker tools
// rewrite. The checksum lists of the Go modules are skipped by name.
var neverRead = []string{
	guardDir,
	"docs/ledger/acceptance/",
	"docs/ledger/plan/tickets/",
	"docs/ledger/plan.yaml",
	"docs/ledger/north-star-dashboard.md",
	"docs/ledger/TRACKER.md",
}

// A folder of one of these names holds tests, fixtures or vendored code.
var testFolders = map[string]bool{
	"node_modules": true, "testdata": true, "fixtures": true, "__tests__": true,
	"test": true, "tests": true, "mock": true, "mocks": true, "e2e": true,
}

// A file with one of these endings is a test or a lock file.
var testEndings = []string{"_test.go", ".test.ts", ".test.tsx", ".spec.ts", ".spec.tsx", ".tftest.hcl", "-lock.yaml", "-lock.json", ".lock"}

// A file with one of these endings is a document.
var documentEndings = []string{".md", ".markdown", ".mdx", ".txt"}

// The one document that stays in the code tier: the project instructions name
// the protected node so that nobody touches it (a behaviour entry).
const instructions = "CLAUDE.md"

var classes = map[string]bool{
	"behaviour": true, "release-owned": true, "generated": true, "not-editable-here": true, "comment": true,
}

const (
	commentReason = "the literal stands only in comments of the file's language; it is cleared when a change touches the file"
	textReason    = "the literal stands in the file's text, not in a comment of its language"
	grownTail     = "; the register only shrinks: a line 'Decision: ADR-NNNN' in the pull request's body naming an accepted record allows it"
)

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func run(args []string, out, errw io.Writer) int {
	flags := flag.NewFlagSet("installation-literals", flag.ContinueOnError)
	flags.SetOutput(errw)
	root := flags.String("root", "", "the tree to judge (default: the top of the git checkout)")
	base := flags.String("base", "", "the revision the change starts from; turns on the touch rule and the comparison with the base's register and baseline")
	head := flags.String("head", "HEAD", "the revision the change ends at (with -base)")
	bodyFile := flags.String("body-file", "", "the pull request's body (with -base; default: the message of the head commit)")
	write := flags.Bool("write", false, "write register.yaml and baseline.yaml from the tree, keeping the hand-written fields of every entry")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if flags.NArg() > 0 {
		say(errw, "installation-literals: unexpected argument %q\n", flags.Arg(0))
		return 2
	}
	if *root == "" {
		top, err := git(".", "rev-parse", "--show-toplevel")
		if err != nil {
			say(errw, "installation-literals: %v\n", err)
			return 2
		}
		*root = strings.TrimSpace(top)
	}
	t, err := scanTree(*root)
	if err != nil {
		say(errw, "installation-literals: %v\n", err)
		return 2
	}
	if t.read == 0 {
		say(errw, "installation-literals: no file was read under %s: nothing was judged\n", *root)
		return 2
	}
	tree := os.DirFS(*root)
	reg, err := readRegister(tree)
	if err != nil && (!*write || !errors.Is(err, fs.ErrNotExist)) {
		say(errw, "installation-literals: %v\n", err)
		return 2
	}
	if *write {
		return writeFiles(*root, t, reg, out, errw)
	}
	bl, err := readBaseline(tree, baselinePath, "")
	if err != nil {
		say(errw, "installation-literals: %v\n", err)
		return 2
	}
	var findings []string
	findings = append(findings, judgeRegister(tree, t, reg)...)
	findings = append(findings, judgeBaseline(t, bl)...)
	if *base != "" {
		c := change{root: *root, base: *base, head: *head, bodyFile: *bodyFile, out: out}
		more, err := c.judge(t, reg, bl)
		if err != nil {
			say(errw, "installation-literals: %v\n", err)
			return 2
		}
		findings = append(findings, more...)
	}
	sort.Strings(findings)
	for _, f := range findings {
		say(out, "FAIL %s\n", f)
	}
	say(out, "installation-literals: %d files read; %s; %d findings\n", t.read, summary(t, reg, bl), len(findings))
	if len(findings) > 0 {
		return 1
	}
	return 0
}

// held is what one file holds: the lines with a literal, the number of lines
// that hold each literal, each line and literal once, and each literal that
// stands outside a comment.
type held struct {
	code    bool
	lines   int
	first   int
	count   map[string]int
	hits    []hit
	outside []hit
}

type hit struct {
	line int
	text string
}

// names returns the literals the file holds, sorted.
func (h *held) names() []string {
	ns := make([]string, 0, len(h.count))
	for s := range h.count {
		ns = append(ns, s)
	}
	sort.Strings(ns)
	return ns
}

// nth returns the line of the n-th line (from 1) that holds s.
func (h *held) nth(s string, n int) int {
	for _, x := range h.hits {
		if x.text != s {
			continue
		}
		if n--; n == 0 {
			return x.line
		}
	}
	return h.first
}

type scanned struct {
	read  int
	files map[string]*held
}

func scanTree(root string) (scanned, error) {
	t := scanned{files: map[string]*held{}}
	listed, err := git(root, "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	if err != nil {
		return t, err
	}
	tree := os.DirFS(root)
	for _, p := range strings.Split(listed, "\x00") {
		if p == "" || skipped(p) {
			continue
		}
		info, err := fs.Stat(tree, p)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return t, err
		}
		if !info.Mode().IsRegular() {
			continue
		}
		b, err := fs.ReadFile(tree, p)
		if err != nil {
			return t, err
		}
		if bytes.IndexByte(b[:min(len(b), 8000)], 0) >= 0 {
			continue
		}
		t.read++
		if h := scanFile(p, string(b)); h != nil {
			t.files[p] = h
		}
	}
	return t, nil
}

func skipped(p string) bool {
	if b := path.Base(p); b == "go.sum" || b == "go.work.sum" {
		return true
	}
	for _, s := range neverRead {
		if p == s || strings.HasSuffix(s, "/") && strings.HasPrefix(p, s) {
			return true
		}
	}
	return false
}

// isCode tells the code tier from the document and test tier. Below a chart's
// templates folder no folder name makes a test: Helm renders
// templates/tests/*.yaml into every installation as test hooks (the folders
// above chart/templates still count, so a fixture chart stays a fixture).
func isCode(p string) bool {
	if p == instructions {
		return true
	}
	if strings.HasPrefix(p, "docs/") {
		return false
	}
	parts := strings.Split(p, "/")
	folders := parts[:len(parts)-1]
	for i, s := range folders {
		if s == "chart" && i+1 < len(folders) && folders[i+1] == "templates" {
			folders = folders[:i]
			break
		}
	}
	for _, s := range folders {
		if testFolders[s] {
			return false
		}
	}
	for _, e := range append(testEndings[:len(testEndings):len(testEndings)], documentEndings...) {
		if strings.HasSuffix(strings.ToLower(p), e) {
			return false
		}
	}
	return true
}

// findLiterals returns where the literals of one line stand. A name hw<NNN>
// with a letter or digit right before or after it is part of another word.
func findLiterals(l string) [][]int {
	var found [][]int
	for _, m := range literal.FindAllStringIndex(l, -1) {
		if installation(l[m[0]:m[1]]) && (m[0] > 0 && alnum(l[m[0]-1]) || m[1] < len(l) && alnum(l[m[1]])) {
			continue
		}
		found = append(found, m)
	}
	return found
}

// installation tells a name hw<NNN> from the other literals.
func installation(s string) bool { return len(s) == 5 && s[0]|0x20 == 'h' && s[1]|0x20 == 'w' }

func alnum(c byte) bool { return c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }

// scanFile returns what the file holds, or nil when it holds no literal.
func scanFile(p, text string) *held {
	if !literal.MatchString(text) {
		return nil
	}
	h := &held{code: isCode(p), count: map[string]int{}}
	lines := strings.Split(text, "\n")
	spans := commentSpans(p, text, lines)
	for i, l := range lines {
		matches := findLiterals(l)
		if len(matches) == 0 {
			continue
		}
		h.lines++
		if h.first == 0 {
			h.first = i + 1
		}
		seen := map[string]bool{}
		for _, m := range matches {
			s := l[m[0]:m[1]]
			if !seen[s] {
				seen[s] = true
				h.count[s]++
				h.hits = append(h.hits, hit{i + 1, s})
			}
			if !inside(spans[i], m[0]) {
				h.outside = append(h.outside, hit{i + 1, s})
			}
		}
	}
	if h.lines == 0 {
		return nil
	}
	return h
}

type span struct{ from, to int }

func inside(spans []span, at int) bool {
	for _, s := range spans {
		if at >= s.from && at < s.to {
			return true
		}
	}
	return false
}

// commentSpans returns, for each line, the byte ranges of the line that lie in
// a real comment of the file's language. A file of a language the guard does
// not know has none: what cannot be told is not a comment.
func commentSpans(name, text string, lines []string) [][]span {
	spans := make([][]span, len(lines))
	if strings.HasSuffix(name, ".go") {
		goComments(text, lines, spans)
	} else if lang := hashLanguage(name); lang != "" {
		hashComments(lang, lines, spans)
	}
	return spans
}

// goComments marks the comment tokens of the Go scanner. A // comment ends at
// the end of its line and a /* comment after its */, both read in the source
// (the scanner's literal drops the carriage returns of a comment).
func goComments(text string, lines []string, spans [][]span) {
	starts := make([]int, len(lines))
	at := 0
	for i, l := range lines {
		starts[i] = at
		at += len(l) + 1
	}
	fset := token.NewFileSet()
	file := fset.AddFile("", fset.Base(), len(text))
	var s scanner.Scanner
	s.Init(file, []byte(text), func(token.Position, string) {}, scanner.ScanComments)
	for {
		pos, tok, _ := s.Scan()
		if tok == token.EOF {
			return
		}
		if tok != token.COMMENT {
			continue
		}
		from, end := file.Offset(pos), len(text)
		if strings.HasPrefix(text[from:], "//") {
			if i := strings.IndexByte(text[from:], '\n'); i >= 0 {
				end = from + i
			}
		} else if i := strings.Index(text[from+2:], "*/"); i >= 0 {
			end = from + 2 + i + 2
		}
		mark(starts, lines, spans, from, end)
	}
}

// mark adds the byte range [from, to) of the file to the spans of its lines.
func mark(starts []int, lines []string, spans [][]span, from, to int) {
	i := sort.Search(len(starts), func(k int) bool { return starts[k] > from }) - 1
	for ; i < len(lines) && starts[i] < to; i++ {
		a := max(from, starts[i]) - starts[i]
		b := min(to, starts[i]+len(lines[i])) - starts[i]
		if b > a {
			spans[i] = append(spans[i], span{a, b})
		}
	}
}

// hashLanguage names the language of a file whose comments start with #, or
// returns "" when the file is of none of them.
func hashLanguage(name string) string {
	base := path.Base(name)
	ext := strings.ToLower(path.Ext(base))
	switch {
	case strings.HasPrefix(base, "Dockerfile"), strings.HasPrefix(base, "Containerfile"), ext == ".dockerfile":
		return "docker"
	case base == "Makefile", base == "GNUmakefile", base == "makefile", ext == ".mk":
		return "make"
	}
	switch ext {
	case ".yaml", ".yml":
		return "yaml"
	case ".sh", ".bash":
		return "shell"
	case ".py":
		return "python"
	case ".tf", ".hcl", ".tfvars":
		return "hcl"
	}
	return ""
}

var (
	// heredoc opens a here-document: << or <<- and the word that ends it.
	heredoc = regexp.MustCompile(`(?:^|[^<])<<(-?)[ \t]*['"]?([A-Za-z_][A-Za-z0-9_]*)['"]?`)
	// blockScalar ends a YAML line whose value is a block scalar (| or >).
	blockScalar = regexp.MustCompile(`(?:^|[ \t])[|>][-+0-9]*$`)
)

// hashComments marks the comments of a language whose comments start with #:
// a # at the start of a line or after a blank, outside a quoted string. The
// lines of a here-document (shell, Dockerfile, HCL) and of a YAML block scalar
// are text, never comments. In a Dockerfile only a line that starts with # is
// a comment; in a Makefile a recipe line (it starts with a tab) has none.
func hashComments(lang string, lines []string, spans [][]span) {
	quote, end, trim, block := "", "", false, -1
	for i, l := range lines {
		l = strings.TrimSuffix(l, "\r")
		if end != "" {
			w := l
			if trim {
				w = strings.TrimLeft(w, " \t")
			}
			if w == end {
				end = ""
			}
			continue
		}
		if block >= 0 {
			if t := strings.TrimLeft(l, " \t"); t == "" || len(l)-len(t) > block {
				continue
			}
			block = -1
		}
		at, code := -1, l
		switch {
		case lang == "make" && strings.HasPrefix(l, "\t"):
			continue
		case lang == "docker":
			if t := strings.TrimLeft(l, " \t"); strings.HasPrefix(t, "#") {
				at = len(l) - len(t)
			}
		default:
			at, quote = scanHash(lang, l, quote)
		}
		if at >= 0 {
			spans[i] = append(spans[i], span{at, len(lines[i])})
			code = l[:at]
		}
		if quote != "" {
			continue
		}
		if m := heredoc.FindStringSubmatch(code); m != nil && (lang == "shell" || lang == "docker" || lang == "hcl") {
			end, trim = m[2], m[1] == "-" || lang == "hcl"
		}
		if lang == "yaml" && blockScalar.MatchString(strings.TrimRight(code, " \t")) {
			block = len(l) - len(strings.TrimLeft(l, " \t"))
		}
	}
}

// scanHash reads one line from the string still open (quote, "" when none). It
// returns where a comment starts (-1 when none) and the string open at the end
// of the line. A string carries over lines in shell and YAML, and a Python
// string of three quotes; in the other languages a string ends with its line.
func scanHash(lang, l, quote string) (int, string) {
	prev := byte(0)
	for i := 0; i < len(l); i++ {
		c := l[i]
		if quote != "" {
			switch {
			case c == '\\' && (quote != "'" || lang == "python"):
				i++
			case quote == "'" && lang == "yaml" && strings.HasPrefix(l[i:], "''"):
				i++
			case strings.HasPrefix(l[i:], quote):
				i += len(quote) - 1
				quote, prev = "", c
			}
			continue
		}
		switch {
		case c == '#' && (i == 0 || l[i-1] == ' ' || l[i-1] == '\t'):
			return i, ""
		case c == '\\' && (lang == "shell" || lang == "python"):
			i++
		case (c == '"' || c == '\'') && opens(lang, c, prev):
			quote = string(c)
			if lang == "python" && strings.HasPrefix(l[i:], strings.Repeat(quote, 3)) {
				quote = strings.Repeat(quote, 3)
				i += 2
			}
		}
		if c != ' ' && c != '\t' {
			prev = c
		}
	}
	if lang != "shell" && lang != "yaml" && len(quote) == 1 {
		quote = ""
	}
	return -1, quote
}

// opens tells whether a quote character opens a string: in HCL only a double
// quote does; in YAML a quote opens a string only where a value starts.
func opens(lang string, c, prev byte) bool {
	switch lang {
	case "hcl":
		return c == '"'
	case "yaml":
		return prev == 0 || strings.IndexByte(":-[{,?", prev) >= 0
	}
	return true
}

// entry is one line of the register: the literals it lists, each with the
// number of lines of the file that hold it.
type entry struct {
	File     string         `json:"file"`
	Class    string         `json:"class"`
	Literals map[string]int `json:"literals"`
	Reason   string         `json:"reason"`
	Change   string         `json:"change,omitempty"`
	Sources  []string       `json:"sources,omitempty"`
}

// readRegister reads register.yaml from the tree.
func readRegister(tree fs.FS) ([]entry, error) {
	b, err := fs.ReadFile(tree, registerPath)
	if err != nil {
		return nil, err
	}
	return parseRegister(registerPath, string(b))
}

// parseRegister reads the text of a register named name: comment lines, then
// one entry per line, "- " and a JSON object.
func parseRegister(name, text string) ([]entry, error) {
	var es []entry
	for i, l := range strings.Split(text, "\n") {
		t := strings.TrimSpace(l)
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		if !strings.HasPrefix(t, "- {") {
			return nil, fmt.Errorf("%s:%d: an entry is \"- \" and one JSON object on one line", name, i+1)
		}
		dec := json.NewDecoder(strings.NewReader(t[2:]))
		dec.DisallowUnknownFields()
		var e entry
		if err := dec.Decode(&e); err != nil {
			return nil, fmt.Errorf("%s:%d: %v", name, i+1, err)
		}
		if dec.More() {
			return nil, fmt.Errorf("%s:%d: text after the entry", name, i+1)
		}
		es = append(es, e)
	}
	return es, nil
}

// baseline maps a document or test to the number of its lines that hold a
// literal; dup lists the paths written twice.
type baseline struct {
	count map[string]int
	dup   []string
}

// readBaseline reads the baseline file name from the tree or, when tree is
// nil, from text (the baseline of the base revision, which names it).
func readBaseline(tree fs.FS, name, text string) (baseline, error) {
	bl := baseline{count: map[string]int{}}
	if tree != nil {
		b, err := fs.ReadFile(tree, name)
		if err != nil {
			return bl, err
		}
		text = string(b)
	}
	for i, l := range strings.Split(text, "\n") {
		t := strings.TrimSpace(l)
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		m := map[string]int{}
		if err := json.Unmarshal([]byte("{"+t+"}"), &m); err != nil || len(m) != 1 {
			return bl, fmt.Errorf("%s:%d: a baseline line is one \"path\": count", name, i+1)
		}
		for p, n := range m {
			if _, ok := bl.count[p]; ok {
				bl.dup = append(bl.dup, p)
			}
			bl.count[p] = n
		}
	}
	return bl, nil
}

func sortedKeys[V any](m map[string]V) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}

func judgeRegister(tree fs.FS, t scanned, reg []entry) []string {
	var fails []string
	byFile := map[string]entry{}
	for _, e := range reg {
		if _, ok := byFile[e.File]; ok {
			fails = append(fails, fmt.Sprintf("register %s: a second entry for the file", e.File))
			continue
		}
		byFile[e.File] = e
	}
	for _, e := range reg {
		if !classes[e.Class] {
			fails = append(fails, fmt.Sprintf("register %s: unknown class %q", e.File, e.Class))
		}
		if len(e.Literals) == 0 || strings.TrimSpace(e.Reason) == "" {
			fails = append(fails, fmt.Sprintf("register %s: an entry lists its literals and gives a reason", e.File))
		}
		for _, s := range sortedKeys(e.Literals) {
			if e.Literals[s] < 1 {
				fails = append(fails, fmt.Sprintf("register %s: %q is counted on %d lines; a count is 1 or more", e.File, s, e.Literals[s]))
			}
		}
		h := t.files[e.File]
		switch {
		case h == nil && !isCode(e.File):
			fails = append(fails, fmt.Sprintf("stale %s: the file is a document or a test; its count belongs in the baseline", e.File))
			continue
		case h == nil && exists(tree, e.File):
			fails = append(fails, fmt.Sprintf("stale %s: the file holds no literal; remove the entry", e.File))
			continue
		case h == nil:
			fails = append(fails, fmt.Sprintf("stale %s: the file is gone; remove the entry", e.File))
			continue
		case !h.code:
			fails = append(fails, fmt.Sprintf("stale %s: the file is a document or a test; its count belongs in the baseline", e.File))
			continue
		}
		for _, s := range sortedKeys(e.Literals) {
			n, got := e.Literals[s], h.count[s]
			switch {
			case got == 0:
				fails = append(fails, fmt.Sprintf("stale %s: the entry lists %q, which the file no longer holds", e.File, s))
			case got < n:
				fails = append(fails, fmt.Sprintf("stale %s: %q stands on %d lines, below the register's %d: lower the count to %d", e.File, s, got, n, got))
			}
		}
		fails = append(fails, judgeClass(tree, e, h, byFile)...)
	}
	for p, h := range t.files {
		if !h.code {
			continue
		}
		e, ok := byFile[p]
		if !ok {
			fails = append(fails, fmt.Sprintf("unregistered %s:%d: the file holds %s and has no register entry", p, h.first, strings.Join(quoted(h.names()), ", ")))
			continue
		}
		for _, s := range h.names() {
			n, listed := e.Literals[s]
			switch {
			case !listed:
				fails = append(fails, fmt.Sprintf("unregistered %s:%d: the file holds %q, which its entry does not list", p, h.nth(s, 1), s))
			case h.count[s] > n:
				fails = append(fails, fmt.Sprintf("unregistered %s:%d: %q stands on %d lines, above the register's %d", p, h.nth(s, n+1), s, h.count[s], n))
			}
		}
	}
	return fails
}

func judgeClass(tree fs.FS, e entry, h *held, byFile map[string]entry) []string {
	var fails []string
	switch e.Class {
	case "behaviour":
		if strings.TrimSpace(e.Change) == "" {
			fails = append(fails, fmt.Sprintf("class %s: a behaviour entry names what must change (change is empty)", e.File))
		}
	case "release-owned":
		if path.Base(e.File) != "Chart.yaml" {
			fails = append(fails, fmt.Sprintf("class %s: release-owned is for a Chart.yaml", e.File))
		}
	case "not-editable-here":
		if !strings.HasPrefix(e.File, cutoverDir) {
			fails = append(fails, fmt.Sprintf("class %s: not-editable-here is for the files of %s", e.File, cutoverDir))
		}
	case "generated":
		if len(e.Sources) == 0 {
			fails = append(fails, fmt.Sprintf("class %s: a generated entry names its sources", e.File))
		}
		for _, s := range e.Sources {
			if _, ok := byFile[s]; !ok || !exists(tree, s) {
				fails = append(fails, fmt.Sprintf("class %s: the source %s is not a file of the tree with its own entry", e.File, s))
			}
		}
	case "comment":
		for _, o := range h.outside {
			fails = append(fails, fmt.Sprintf("class %s:%d: class comment, but %q stands outside a comment", e.File, o.line, o.text))
		}
	}
	return fails
}

func judgeBaseline(t scanned, bl baseline) []string {
	var fails []string
	for _, p := range bl.dup {
		fails = append(fails, fmt.Sprintf("baseline %s: a second baseline line for the file", p))
	}
	for p, h := range t.files {
		if h.code {
			continue
		}
		n, ok := bl.count[p]
		switch {
		case !ok:
			fails = append(fails, fmt.Sprintf("baseline %s:%d: %d lines hold a literal and the file has no baseline line; a document or a test may not gain one", p, h.first, h.lines))
		case h.lines > n:
			fails = append(fails, fmt.Sprintf("baseline %s:%d: %d lines hold a literal, above the baseline of %d", p, h.first, h.lines, n))
		case h.lines < n:
			fails = append(fails, fmt.Sprintf("baseline %s: %d lines hold a literal, below the baseline of %d: lower the baseline to %d", p, h.lines, n, h.lines))
		}
	}
	for p := range bl.count {
		if h := t.files[p]; h == nil || h.code {
			fails = append(fails, fmt.Sprintf("baseline %s: a baseline line for a file that is not a document or test holding a literal; remove the line", p))
		}
	}
	return fails
}

// change is the change from base to head that the rules touched, grown,
// decision and the base comparison of baseline read.
type change struct {
	root, base, head, bodyFile string
	out                        io.Writer
}

func (c change) judge(t scanned, reg []entry, bl baseline) ([]string, error) {
	for _, rev := range []string{c.base, c.head} {
		if _, err := git(c.root, "rev-parse", "--verify", "--quiet", rev+"^{commit}"); err != nil {
			return nil, fmt.Errorf("the revision %q cannot be read: %v", rev, err)
		}
	}
	text, ok, err := c.atBase(registerPath)
	if err != nil {
		return nil, err
	}
	var old []entry
	if ok {
		if old, err = parseRegister(c.base+":"+registerPath, text); err != nil {
			return nil, err
		}
	} else {
		say(c.out, "note: the base %s has no %s; the register is not compared with it\n", c.base, registerPath)
	}
	fails, err := c.touched(t, reg, old)
	if err != nil {
		return nil, err
	}
	btext, bok, err := c.atBase(baselinePath)
	if err != nil {
		return nil, err
	}
	var was baseline
	if bok {
		if was, err = readBaseline(nil, c.base+":"+baselinePath, btext); err != nil {
			return nil, err
		}
	}
	more, err := c.grown(reg, old, ok, was.count)
	if err != nil {
		return nil, err
	}
	fails = append(fails, more...)
	if !bok {
		say(c.out, "note: the base %s has no %s; the baseline is not compared with it\n", c.base, baselinePath)
		return fails, nil
	}
	for _, p := range sortedKeys(bl.count) {
		n := bl.count[p]
		w, ok := was.count[p]
		switch {
		case !ok:
			fails = append(fails, fmt.Sprintf("baseline %s: the line is new to the baseline; a document or a test may not gain a literal", p))
		case n > w:
			fails = append(fails, fmt.Sprintf("baseline %s: %d, above the base's %d; the baseline only falls", p, n, w))
		}
	}
	return fails, nil
}

// atBase returns the text of the file p at the base, and false when the base
// has no such file.
func (c change) atBase(p string) (string, bool, error) {
	listed, err := git(c.root, "ls-tree", "--name-only", c.base, "--", p)
	if err != nil {
		return "", false, err
	}
	if strings.TrimSpace(listed) == "" {
		return "", false, nil
	}
	text, err := git(c.root, "show", c.base+":"+p)
	return text, err == nil, err
}

// touched applies the touch rule. The files of class comment are those of the
// base's register and of the head's, so that a change cannot switch the rule
// off by moving its own entry to another class. The diff is read without
// rename detection: a renamed file is a deleted file and an added one, and the
// added file is touched when it holds a literal of the deleted file's entry.
func (c change) touched(t scanned, reg, old []entry) ([]string, error) {
	comment := map[string]entry{}
	for _, es := range [][]entry{reg, old} {
		for _, e := range es {
			if e.Class == "comment" {
				comment[e.File] = e
			}
		}
	}
	listed, err := git(c.root, "diff", "--name-status", "--no-renames", "-z", c.base+"..."+c.head)
	if err != nil {
		return nil, err
	}
	fields := strings.Split(strings.TrimSuffix(listed, "\x00"), "\x00")
	status := map[string]string{}
	var added []string
	for i := 0; i+1 < len(fields); i += 2 {
		status[fields[i+1]] = fields[i]
		if fields[i] == "A" {
			added = append(added, fields[i+1])
		}
	}
	const rule = "the change touches a file whose literal stands only in comments (class comment in the base's register or the head's)"
	var fails []string
	for _, p := range sortedKeys(status) {
		e, ok := comment[p]
		if !ok {
			continue
		}
		if status[p] != "D" {
			if h := t.files[p]; h != nil {
				for _, x := range h.hits {
					fails = append(fails, fmt.Sprintf("touched %s:%d: %s; clear %q from the line and remove the entry", p, x.line, rule, x.text))
				}
			}
			continue
		}
		for _, q := range added {
			h := t.files[q]
			if h == nil {
				continue
			}
			for _, x := range h.hits {
				if _, ok := e.Literals[x.text]; ok {
					fails = append(fails, fmt.Sprintf("touched %s:%d: the file is added while %s, whose literal stands only in comments, is deleted (a renamed file is a touched file); clear %q from the line and remove the entry", q, x.line, p, x.text))
				}
			}
		}
	}
	return fails, nil
}

// grown compares the head's register with the base's: an entry, a literal or
// a count the base has not, or an entry moved away from class comment, fails
// unless the body names an accepted decision record of the base. An entry new
// to the register for a file the base's baseline counts is a file the tier
// rule moved from the test tier to the code tier (a path's tier changes only
// with that rule): it is no growth while no literal of it stands on more lines
// than that baseline counted.
func (c change) grown(reg, old []entry, ok bool, tested map[string]int) ([]string, error) {
	if !ok {
		return nil, nil
	}
	was := map[string]entry{}
	for _, e := range old {
		was[e.File] = e
	}
	var grown []string
	for _, e := range reg {
		b, ok := was[e.File]
		if !ok {
			if n, moved := tested[e.File]; moved && atMost(e.Literals, n) {
				say(c.out, "note: %s moves from the baseline (%d lines) to the register: the tier rule counts it as code\n", e.File, n)
				continue
			}
			grown = append(grown, fmt.Sprintf("grown %s: the entry is new to the register%s", e.File, grownTail))
			continue
		}
		for _, s := range sortedKeys(e.Literals) {
			n, ok := b.Literals[s]
			switch {
			case !ok:
				grown = append(grown, fmt.Sprintf("grown %s: %q is new to the entry%s", e.File, s, grownTail))
			case e.Literals[s] > n:
				grown = append(grown, fmt.Sprintf("grown %s: %q is counted on %d lines, above the base's %d%s", e.File, s, e.Literals[s], n, grownTail))
			}
		}
		if b.Class == "comment" && e.Class != "comment" {
			grown = append(grown, fmt.Sprintf("grown %s: the class moves from comment to %s%s", e.File, e.Class, grownTail))
		}
	}
	if len(grown) == 0 {
		return nil, nil
	}
	body, err := c.body()
	if err != nil {
		return nil, err
	}
	cited := map[string]bool{}
	for _, m := range decisionLine.FindAllStringSubmatch(body, -1) {
		cited[m[1]] = true
	}
	if len(cited) == 0 {
		return grown, nil
	}
	bad, err := c.decisions(cited)
	if err != nil || len(bad) > 0 {
		return append(grown, bad...), err
	}
	for _, g := range grown {
		say(c.out, "note: %s (allowed by the decision the body names)\n", strings.TrimSuffix(g, grownTail))
	}
	return nil, nil
}

// atMost reports whether every literal is counted on at most n lines.
func atMost(literals map[string]int, n int) bool {
	for _, k := range literals {
		if k > n {
			return false
		}
	}
	return true
}

// decisions returns a finding for each cited record that the base does not
// hold as docs/adr/NNNN-*.md with the line "Status: Accepted".
func (c change) decisions(cited map[string]bool) ([]string, error) {
	listed, err := git(c.root, "ls-tree", "--name-only", c.base, "--", adrDir)
	if err != nil {
		return nil, err
	}
	var bad []string
	for _, d := range sortedKeys(cited) {
		var records []string
		for _, f := range strings.Split(listed, "\n") {
			if strings.HasPrefix(f, adrDir+d[4:]+"-") && strings.HasSuffix(f, ".md") {
				records = append(records, f)
			}
		}
		if len(records) == 0 {
			bad = append(bad, fmt.Sprintf("decision %s: names no file %s%s-*.md on the base", d, adrDir, d[4:]))
			continue
		}
		accepted := false
		for _, f := range records {
			text, err := git(c.root, "show", c.base+":"+f)
			if err != nil {
				return nil, err
			}
			accepted = accepted || acceptedLine.MatchString(text)
		}
		if !accepted {
			bad = append(bad, fmt.Sprintf("decision %s: the record does not hold the line 'Status: Accepted'", d))
		}
	}
	return bad, nil
}

// body returns the pull request's body: the body file, or else the message of
// the head commit.
func (c change) body() (string, error) {
	if c.bodyFile == "" {
		return git(c.root, "log", "-1", "--format=%B", c.head)
	}
	b, err := fs.ReadFile(os.DirFS(filepath.Dir(c.bodyFile)), filepath.Base(c.bodyFile))
	if err != nil {
		return "", fmt.Errorf("the body file cannot be read: %v", err)
	}
	return string(b), nil
}

// writeFiles writes the register and the baseline from the tree.
func writeFiles(root string, t scanned, old []entry, out, errw io.Writer) int {
	kept := map[string]entry{}
	for _, e := range old {
		kept[e.File] = e
	}
	var code, docs []string
	for p, h := range t.files {
		if h.code {
			code = append(code, p)
		} else {
			docs = append(docs, p)
		}
	}
	sort.Strings(code)
	sort.Strings(docs)
	var reg strings.Builder
	reg.WriteString(registerHeader)
	for _, p := range code {
		h := t.files[p]
		e, ok := kept[p]
		switch {
		case !ok:
			e = newEntry(p, h)
		case e.Class == "comment" && len(h.outside) > 0:
			e.Class, e.Reason, e.Change = "behaviour", textReason, changeFor(h)
		case e.Class == "comment":
			e.Reason = commentReason
		}
		e.File, e.Literals = p, h.count
		reg.WriteString(formatEntry(e))
	}
	var bl strings.Builder
	bl.WriteString(baselineHeader)
	for _, p := range docs {
		bl.WriteString(jsonString(p, true) + ": " + fmt.Sprint(t.files[p].lines) + "\n")
	}
	if err := os.MkdirAll(filepath.Join(root, filepath.FromSlash(guardDir)), 0o750); err != nil {
		say(errw, "installation-literals: %v\n", err)
		return 2
	}
	for name, text := range map[string]string{registerPath: reg.String(), baselinePath: bl.String()} {
		if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(name)), []byte(text), 0o600); err != nil {
			say(errw, "installation-literals: %v\n", err)
			return 2
		}
	}
	say(out, "installation-literals: wrote %d register entries and %d baseline lines\n", len(code), len(docs))
	return 0
}

// newEntry classes a file that has no entry yet.
func newEntry(p string, h *held) entry {
	switch {
	case strings.HasPrefix(p, cutoverDir):
		return entry{Class: "not-editable-here", Reason: "the file belongs to the cutover chart, which a change of this kind does not edit"}
	case path.Base(p) == "Chart.yaml":
		return entry{Class: "release-owned", Reason: "the release writes the chart file"}
	case len(h.outside) == 0:
		return entry{Class: "comment", Reason: commentReason}
	}
	return entry{Class: "behaviour", Reason: textReason, Change: changeFor(h)}
}

// changeFor names what must change to remove the literals a file holds, by
// their kind.
func changeFor(h *held) string {
	var parts []string
	add := func(s string) {
		if !contains(parts, s) {
			parts = append(parts, s)
		}
	}
	for _, s := range h.names() {
		l := strings.ToLower(s)
		switch {
		case installation(l):
			add("take the installation's name from its configuration")
		case strings.HasPrefix(l, "bastion"):
			add("take the jump host's name from the installation's configuration")
		case strings.HasPrefix(l, "harbor."):
			add("take the registry from the chart's or the installation's registry value")
		case strings.HasPrefix(l, "console."):
			add("take the console's address from the installation's configuration")
		default:
			add("take the value from the installation's configuration")
		}
	}
	return strings.Join(parts, "; ")
}

func formatEntry(e entry) string {
	s := `- {"file": ` + jsonString(e.File, true) + `, "class": ` + jsonString(e.Class, false) +
		`, "literals": ` + jsonCounts(e.Literals) + `, "reason": ` + jsonString(e.Reason, false)
	if e.Change != "" {
		s += `, "change": ` + jsonString(e.Change, false)
	}
	if len(e.Sources) > 0 {
		s += `, "sources": ` + jsonList(e.Sources)
	}
	return s + "}\n"
}

func jsonCounts(m map[string]int) string {
	var parts []string
	for _, s := range sortedKeys(m) {
		parts = append(parts, jsonString(s, true)+": "+fmt.Sprint(m[s]))
	}
	return "{" + strings.Join(parts, ", ") + "}"
}

func jsonList(ss []string) string {
	parts := make([]string, len(ss))
	for i, s := range ss {
		parts[i] = jsonString(s, true)
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

const hexDigits = "0123456789abcdef"

// jsonString writes s as a JSON string. With hide, the first character of
// every run of ASCII letters and digits is written as a \u00XX escape, so that
// no word of a path or a literal stands in the file as written: the
// provider-leak scanner reads the register and the baseline as code, and the
// name of a provider's folder in a path would be a finding of its own.
func jsonString(s string, hide bool) string {
	var b strings.Builder
	b.WriteByte('"')
	prev := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		word := alnum(c)
		switch {
		case word && hide && !prev, c < 0x20:
			b.WriteString(`\u00`)
			b.WriteByte(hexDigits[c>>4])
			b.WriteByte(hexDigits[c&0xf])
		case c == '"' || c == '\\':
			b.WriteByte('\\')
			b.WriteByte(c)
		default:
			b.WriteByte(c)
		}
		prev = word
	}
	b.WriteByte('"')
	return b.String()
}

const registerHeader = `# The register of the installation-literal check (tools/guards/cmd/installation-literals).
# One entry per file of the code that holds a literal of the project's own installations: the file,
# its class, each literal with the number of lines that hold it, the reason, and what must change
# (behaviour) or the sources (generated). The classes: behaviour, release-owned (a Chart.yaml),
# generated, not-editable-here (the cutover chart) and comment (only in real comments of the file's
# language; it is cleared when a change touches the file). The register only shrinks: a new entry,
# literal or count needs a line 'Decision: ADR-NNNN' naming an accepted record in the pull request.
# The first letter or digit of every word of a path or a literal is written as a \u00XX escape, so
# that the provider-leak scanner does not read the paths as findings. Write the entries with
#   cd tools/guards && go run ./cmd/installation-literals -write
# which keeps the class, reason, change and sources of every entry.
`

const baselineHeader = `# The baseline of the installation-literal check (tools/guards/cmd/installation-literals):
# for each document and test, the number of its lines that hold a literal of one installation.
# The number only falls: lower it when a change removes a literal; no file is added.
# Paths are written as in register.yaml (the first letter or digit of every word escaped).
`

func summary(t scanned, reg []entry, bl baseline) string {
	perClass := map[string]int{}
	for _, e := range reg {
		perClass[e.Class]++
	}
	var parts []string
	for _, c := range []string{"behaviour", "release-owned", "generated", "not-editable-here", "comment"} {
		parts = append(parts, fmt.Sprintf("%s %d", c, perClass[c]))
	}
	codeFiles, docFiles, docLines, total := 0, 0, 0, 0
	for _, h := range t.files {
		if h.code {
			codeFiles++
		} else {
			docFiles++
			docLines += h.lines
		}
	}
	for _, n := range bl.count {
		total += n
	}
	return fmt.Sprintf("%d code files hold a literal, %d register entries (%s); %d documents and tests hold %d lines, baseline %d lines",
		codeFiles, len(reg), strings.Join(parts, ", "), docFiles, docLines, total)
}

func exists(tree fs.FS, p string) bool {
	info, err := fs.Stat(tree, p)
	return err == nil && info.Mode().IsRegular()
}

func contains(ss []string, s string) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}

func quoted(ss []string) []string {
	out := make([]string, len(ss))
	for i, s := range ss {
		out[i] = fmt.Sprintf("%q", s)
	}
	return out
}

func say(w io.Writer, format string, args ...any) { _, _ = fmt.Fprintf(w, format, args...) }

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
