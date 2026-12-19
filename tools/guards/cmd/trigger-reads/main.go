// Command trigger-reads keeps a pull-request check starting when a file it
// reads changes.
//
// A workflow with a pull_request path filter (`paths:` or `paths-ignore:`)
// starts only when a changed path passes the filter. A step that reads a file
// the filter does not cover is not started when that file changes, so the
// change merges without the check it breaks and main goes red. Four times in
// three days in December 2026: the render test of cloud-init (`golden`) read
// every kit file; a chart test of the catalyst chart read a Go constant that
// moved into core/controllers/pkg/mailsettings; the foundation gate's unit
// tests read chart folders their workflow did not list; a policy chart's
// count pin moved under it.
//
// For every workflow under .github/workflows that runs on pull_request with a
// path filter, the guard lists what its steps read and fails on a read no
// filter pattern lets start the workflow. What a workflow reads:
//
//	(a) every repository path written literally in its run: lines, and every
//	    local action or reusable workflow it uses (uses: ./...);
//	(b) one level deeper: the paths written literally in every script those
//	    run: lines name (a .sh or .py file of the tree), in the Go source of
//	    every package a run: line runs with `go run` or `go test` (test files
//	    too for go test; ./... takes the sub-packages), and in the run: lines
//	    of a used local action or reusable workflow. A script those name is a
//	    read; its own contents are not followed;
//	(c) reads.yaml beside this file: scripts a workflow runs that no run: line
//	    names (runs:, a glob such as the chart tests of the chart-tests matrix)
//	    and reads no literal path shows (reads:), each declared by hand.
//
// A path counts when it names a file or folder of the tree: as written from
// the repository root, or from the folder of the script that holds it, a
// folder a run: line enters with cd, or a working-directory of the workflow.
// The part after the last shell variable counts ("$REPO/core/x.go" reads
// core/x.go); a word with a glob character (* ? [) is not read. Comment lines
// and echo/printf lines name paths, they do not read them. A folder read
// needs every file under it to start the workflow.
//
// Not seen, so declare it in reads.yaml when it matters: a path built from
// parts (filepath.Join("..", "platform"), "$dir/$name"); a glob; a read two
// levels down (a script a script runs, a Go package a package imports); what
// a container image, an external action or a tool's own config reads.
//
// For scripts declared with `matrix: chart` (the chart tests that
// scripts/chart-tests-pr-matrix.sh selects through tools/guards/cmd/chart-suites)
// the guard also holds the matrix:
// it selects a chart's tests when the chart's own folder changes or when a
// changed path outside every chart folder is named by them, never when
// another chart's folder changes, so such a read is a finding (matrix).
//
// reads.yaml also holds the reads accepted as gaps (accepted:, a workflow and
// a path, with the reason the path is not added: the check is heavy and a
// cheaper check covers the read, or none does) and the paths that are not
// reads that matter (ignore:, a pattern with its reason; with a workflow: it
// holds for that workflow only, as for a document or a path a script only
// prints). Every entry needs a reason; an accepted entry that clears no gap,
// and a workflow's ignore entry that clears no read, are stale and fail.
//
// -simulate BASE HEAD measures what a change of filters costs: for each of the
// last -changes pull requests merged on HEAD's first-parent line (files from
// git diff of the merge against its first parent) it counts the path-filtered
// workflows that would start under BASE's filters and under HEAD's, and prints
// the median and maximum before and after, the workflows whose starts grew
// most, and the added pattern lines that cause the new starts.
//
// Filter patterns follow GitHub's: `**` matches any characters, `*` any but
// `/`, a leading `!` excludes, and the last matching pattern decides. A
// pattern with another special character (? + [) is not read and is a
// finding. A workflow whose pull_request has no path filter always starts and
// is not judged; nor is the push filter.
//
// Usage, from tools/guards:
//
//	go run ./cmd/trigger-reads [-root R] [-register F]   exit 1 on a finding, 2 when a file cannot be read
//	go run ./cmd/trigger-reads -simulate [-changes N] BASE HEAD   prints the start counts, exit 2 on a git error
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"regexp"
	"sort"
	"strings"
)

const (
	event        = "pull_request"
	workflowsDir = ".github/workflows"
	registerPath = "tools/guards/cmd/trigger-reads/reads.yaml"
)

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

type report struct {
	out      io.Writer
	findings int
}

func (r *report) fail(rule, at, format string, args ...any) {
	r.findings++
	say(r.out, "FAIL %s %s: %s\n", rule, at, fmt.Sprintf(format, args...))
}

func run(args []string, out, errw io.Writer) int {
	flags := flag.NewFlagSet("trigger-reads", flag.ContinueOnError)
	flags.SetOutput(errw)
	root := flags.String("root", "", "the repository root (default: the top of the Git tree of the working folder)")
	regFile := flags.String("register", registerPath, "the register, relative to the root")
	list := flags.Bool("reads", false, "also print every read of every workflow with a path filter")
	sim := flags.Bool("simulate", false, "-simulate <base> <head>: count the workflows with a path filter that the last merged pull requests start under the triggers of each revision (see simulate.go)")
	changes := flags.Int("changes", 60, "with -simulate: how many merged pull requests")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *root == "" {
		top, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
		if err != nil {
			say(errw, "trigger-reads: cannot find the repository root: %v\n", err)
			return 2
		}
		*root = strings.TrimSpace(string(top))
	}
	if *sim {
		if flags.NArg() != 2 || *changes < 1 {
			say(errw, "trigger-reads: -simulate takes two revisions, base and head, and -changes at least 1\n")
			return 2
		}
		if err := simulate(*root, flags.Arg(0), flags.Arg(1), *changes, out); err != nil {
			say(errw, "trigger-reads: %v\n", err)
			return 2
		}
		return 0
	}
	t := &tree{fsys: os.DirFS(*root), dirs: map[string][]string{}}
	r := &report{out: out}
	src, err := fs.ReadFile(t.fsys, *regFile)
	if err != nil {
		say(errw, "trigger-reads: %v\n", err)
		return 2
	}
	reg, err := parseRegister(string(src))
	if err != nil {
		say(errw, "trigger-reads: %s: %v\n", *regFile, err)
		return 2
	}
	reg.check(r, t, *regFile)
	names, err := fs.Glob(t.fsys, workflowsDir+"/*.y*ml")
	if err != nil {
		say(errw, "trigger-reads: %v\n", err)
		return 2
	}
	sort.Strings(names)
	filtered, total, gaps := 0, 0, 0
	for _, wf := range names {
		doc, err := fs.ReadFile(t.fsys, wf)
		if err != nil {
			say(errw, "trigger-reads: %v\n", err)
			return 2
		}
		f, on, err := eventFilter(string(doc), event)
		if err != nil {
			r.fail("event", wf, "%v", err)
			continue
		}
		if !on || f.any {
			continue
		}
		filtered++
		for _, bad := range f.unreadable {
			r.fail("pattern", wf, "pattern %q holds a character this guard does not read (only *, ** and a leading !)", bad)
		}
		reads := collect(t, reg, wf, string(doc))
		total += len(reads)
		for _, rd := range reads {
			if *list {
				say(out, "READ %s: %s by %s\n", wf, rd.shown(), rd.where())
			}
			if reg.ignored(wf, rd.path) {
				continue
			}
			rule, why := judge(t, f, rd)
			if rule == "" {
				continue
			}
			gaps++
			if e := reg.accept(wf, rd.path); e != nil {
				say(out, "ACCEPTED %s: %s (%s): %s\n", wf, rd.path, rd.by, e.f["reason"])
				continue
			}
			r.fail(rule, wf, "%s is read by %s; %s", rd.shown(), rd.where(), why)
		}
	}
	for _, e := range reg.sections["accepted"] {
		if !e.used && strings.TrimSpace(e.f["reason"]) != "" {
			r.fail("stale", fmt.Sprintf("%s:%d", *regFile, e.at), "accepted %s %s clears no gap: delete the entry", e.f["workflow"], e.f["path"])
		}
	}
	for _, e := range reg.sections["ignore"] {
		if !e.used && e.f["workflow"] != "" && strings.TrimSpace(e.f["reason"]) != "" {
			r.fail("stale", fmt.Sprintf("%s:%d", *regFile, e.at), "ignore %s %s clears no read: delete the entry", e.f["workflow"], e.f["path"])
		}
	}
	say(out, "trigger-reads: %d workflows run on %s with a path filter; %d reads; %d gaps (%d accepted in %s)\n", filtered, event, total, gaps, reg.accepted, *regFile)
	if r.findings > 0 {
		say(out, "trigger-reads: %d finding(s). A check must start when a file it reads changes: add the path to the workflow's pull_request paths, or declare the gap in %s with its reason.\n", r.findings, *regFile)
		return 1
	}
	return 0
}

// judge says whether a change to the read starts the workflow and, for the
// chart tests of the matrix, whether the matrix selects the reading chart.
func judge(t *tree, f filter, rd read) (rule, why string) {
	files := []string{rd.path}
	if rd.dir {
		files = t.files(rd.path)
	}
	var miss []string
	for _, p := range files {
		if !f.runs(p) {
			miss = append(miss, p)
		}
	}
	if len(miss) > 0 {
		fix := fmt.Sprintf("; fix: add the line - '%s' under on.%s.paths, or an accepted entry with its reason in reads.yaml", rd.line(), event)
		if rd.dir {
			return "uncovered", fmt.Sprintf("a change to %d of its %d files (%s first) does not start the workflow on %s%s", len(miss), len(files), miss[0], event, fix)
		}
		return "uncovered", "a change to it does not start the workflow on " + event + fix
	}
	if rd.owner != "" && !strings.HasPrefix(rd.path+"/", rd.owner+"/") && chartDir.MatchString(rd.path+"/") {
		return "matrix", fmt.Sprintf("a change to it starts the workflow, but tools/guards/cmd/chart-suites selects the tests of %s only on a change in their own chart or outside every chart folder; fix: an accepted entry with its reason in reads.yaml", path.Dir(rd.owner))
	}
	return "", ""
}

var chartDir = regexp.MustCompile(`^(platform|products)/[^/]+/chart/`)

// read is one path a workflow reads and where it is written.
type read struct {
	path  string
	dir   bool
	by    string // file:line that names it
	via   string // the script or package that holds that line ("" for the workflow itself)
	owner string // the chart folder of a matrix chart test, else ""
	more  int    // other places that name the same path
}

func (rd read) shown() string {
	if rd.dir {
		return rd.path + "/"
	}
	return rd.path
}

// line is the trigger path that covers the read: the file itself, or every
// file under the folder.
func (rd read) line() string {
	if rd.dir {
		return rd.path + "/**"
	}
	return rd.path
}

func (rd read) where() string {
	s := rd.by
	if rd.more > 0 {
		s += fmt.Sprintf(" and %d more", rd.more)
	}
	return s
}

// tree is the repository as files and folders.
type tree struct {
	fsys fs.FS
	dirs map[string][]string
}

func (t *tree) stat(p string) (exists, dir bool) {
	if p == "" || p == "." || p == ".git" || strings.HasPrefix(p, ".git/") {
		return false, false
	}
	st, err := fs.Stat(t.fsys, p)
	if err != nil {
		return false, false
	}
	return true, st.IsDir()
}

// files lists the files under a folder (no .git, node_modules).
func (t *tree) files(dir string) []string {
	if got, ok := t.dirs[dir]; ok {
		return got
	}
	var out []string
	_ = fs.WalkDir(t.fsys, dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() && (d.Name() == ".git" || d.Name() == "node_modules") {
			return fs.SkipDir
		}
		if !d.IsDir() {
			out = append(out, p)
		}
		return nil
	})
	t.dirs[dir] = out
	return out
}

// collector gathers the reads of one workflow, one per path.
type collector struct {
	t     *tree
	wf    string
	order []string
	reads map[string]*read
	seen  map[string]bool // scripts and packages already scanned
}

func (c *collector) add(p string, dir bool, by, via, owner string) {
	if got, ok := c.reads[p]; ok {
		got.more++
		return
	}
	c.reads[p] = &read{path: p, dir: dir, by: by, via: via, owner: owner}
	c.order = append(c.order, p)
}

func collect(t *tree, reg *register, wf, doc string) []read {
	c := &collector{t: t, wf: wf, reads: map[string]*read{}, seen: map[string]bool{}}
	all := numbered(doc)
	var workdirs []string
	for _, l := range all {
		k, v, ok := strings.Cut(strings.TrimPrefix(l.text, "- "), ":")
		if ok && strings.TrimSpace(k) == "working-directory" {
			if d := path.Clean(unquote(v)); d != "." {
				if ok, isDir := t.stat(d); ok && isDir {
					workdirs = append(workdirs, d)
				}
			}
		}
	}
	for _, blk := range runBlocks(all) {
		c.runLines(blk, wf, workdirs, true)
	}
	for i, l := range all {
		k, v, ok := strings.Cut(strings.TrimPrefix(l.text, "- "), ":")
		if !ok || strings.TrimSpace(k) != "uses" || skippedOnPR(all, i) {
			continue
		}
		u := unquote(v)
		if !strings.HasPrefix(u, "./") {
			continue
		}
		p := path.Clean(u)
		exists, dir := t.stat(p)
		if !exists {
			continue
		}
		at := fmt.Sprintf("%s:%d", wf, l.n)
		c.add(p, dir, at, "", "")
		action := p
		if dir {
			action = ""
			for _, n := range []string{"action.yml", "action.yaml"} {
				if ok, isDir := t.stat(p + "/" + n); ok && !isDir {
					action = p + "/" + n
				}
			}
		}
		if action == "" || c.seen[action] {
			continue
		}
		c.seen[action] = true
		if src, err := fs.ReadFile(t.fsys, action); err == nil {
			for _, blk := range runBlocks(numbered(string(src))) {
				c.runLines(blk, action, []string{path.Dir(action)}, false)
			}
		}
	}
	for _, e := range reg.sections["runs"] {
		if e.f["workflow"] != wf {
			continue
		}
		scripts, _ := fs.Glob(t.fsys, e.f["scripts"])
		for _, s := range scripts {
			owner := ""
			if e.f["matrix"] == "chart" {
				if m := chartDir.FindString(s); m != "" {
					owner = strings.TrimSuffix(m, "/")
				}
			}
			c.add(s, false, fmt.Sprintf("%s:%d", registerPath, e.at), "", "")
			c.script(s, owner)
		}
	}
	for _, e := range reg.sections["reads"] {
		if e.f["workflow"] != wf {
			continue
		}
		p := path.Clean(e.f["path"])
		if exists, dir := t.stat(p); exists {
			c.add(p, dir, fmt.Sprintf("%s:%d (%s)", registerPath, e.at, e.f["by"]), "", "")
		}
	}
	out := make([]read, 0, len(c.order))
	for _, p := range c.order {
		out = append(out, *c.reads[p])
	}
	return out
}

var goCmd = regexp.MustCompile(`\bgo\s+(run|test)\s+([^;&|]*)`)
var cdCmd = regexp.MustCompile(`(?:^|[\s;&(])cd\s+([^\s;&|)]+)`)

// runLines reads the run: lines of one step of a workflow (deep: scripts and
// Go packages they run are scanned one level) or of a used action (not deep).
func (c *collector) runLines(blk []line, file string, workdirs []string, deep bool) {
	bases := append([]string(nil), workdirs...)
	for _, l := range blk {
		if skipLine(l.text, "#") {
			continue
		}
		text := stripComment(l.text)
		at := fmt.Sprintf("%s:%d", file, l.n)
		entered := map[string]bool{}
		for _, m := range cdCmd.FindAllStringSubmatch(text, -1) {
			if d, ok := c.resolve(unquote(m[1]), bases, true); ok {
				bases = append([]string{d}, bases...)
				entered[d] = true
			}
		}
		for _, cand := range candidates(text) {
			p, ok := c.resolve(cand, bases, false)
			if !ok || entered[p] {
				continue
			}
			_, dir := c.t.stat(p)
			c.add(p, dir, at, "", "")
			if deep && !dir && (strings.HasSuffix(p, ".sh") || strings.HasSuffix(p, ".py")) {
				c.script(p, "")
			}
		}
		if !deep {
			continue
		}
		for _, m := range goCmd.FindAllStringSubmatch(text, -1) {
			for _, arg := range strings.Fields(m[2]) {
				arg = unquote(arg)
				if strings.HasPrefix(arg, "-") {
					continue
				}
				recursive := strings.HasSuffix(arg, "/...")
				arg = strings.TrimSuffix(arg, "/...")
				if arg == "." && len(bases) > 0 {
					arg = bases[0]
				}
				p, ok := c.resolve(arg, bases, true)
				if !ok {
					continue
				}
				c.add(p, true, at, "", "")
				c.goPackages(p, m[1] == "test", recursive)
			}
		}
	}
}

// script scans one script (one level: the paths it names are reads, the
// scripts it names are not followed).
func (c *collector) script(p, owner string) {
	if c.seen[p] {
		return
	}
	c.seen[p] = true
	src, err := fs.ReadFile(c.t.fsys, p)
	if err != nil {
		return
	}
	c.scan(p, string(src), "#", owner)
}

func (c *collector) goPackages(dir string, tests, recursive bool) {
	var dirs []string
	if recursive {
		_ = fs.WalkDir(c.t.fsys, dir, func(p string, d fs.DirEntry, err error) error {
			if err == nil && d.IsDir() {
				if n := d.Name(); p != dir && (n == "testdata" || n == "vendor" || n == "node_modules" || strings.HasPrefix(n, ".")) {
					return fs.SkipDir
				}
				dirs = append(dirs, p)
			}
			return nil
		})
	} else {
		dirs = []string{dir}
	}
	for _, d := range dirs {
		entries, err := fs.ReadDir(c.t.fsys, d)
		if err != nil {
			continue
		}
		for _, e := range entries {
			n := e.Name()
			if e.IsDir() || !strings.HasSuffix(n, ".go") || (!tests && strings.HasSuffix(n, "_test.go")) {
				continue
			}
			p := d + "/" + n
			if c.seen[p] {
				continue
			}
			c.seen[p] = true
			if src, err := fs.ReadFile(c.t.fsys, p); err == nil {
				c.scan(p, string(src), "//", "")
			}
		}
	}
}

// scan records the paths one file names, resolved from the repository root
// or from the file's own folder.
func (c *collector) scan(file, src, comment, owner string) {
	bases := []string{path.Dir(file)}
	for i, raw := range strings.Split(src, "\n") {
		text := strings.TrimSpace(raw)
		if skipLine(text, comment) {
			continue
		}
		if comment == "#" {
			text = stripComment(text)
		} else {
			text = stripGoComment(text)
		}
		for _, cand := range candidates(text) {
			p, ok := c.resolve(cand, bases, false)
			if !ok || p == file {
				continue
			}
			_, dir := c.t.stat(p)
			c.add(p, dir, fmt.Sprintf("%s:%d", file, i+1), file, owner)
		}
	}
}

func skipLine(text, comment string) bool {
	if text == "" || strings.HasPrefix(text, comment) {
		return true
	}
	for _, w := range []string{"echo", "printf"} {
		if text == w || strings.HasPrefix(text, w+" ") {
			return true
		}
	}
	return false
}

// resolve turns a written path into a path of the tree: from the root when
// it has two segments at least, else (or failing that) from each base folder.
// A path written with ./ or ../ is tried from the bases first.
func (c *collector) resolve(cand string, bases []string, wantDir bool) (string, bool) {
	try := func(p string) (string, bool) {
		p = path.Clean(p)
		if p == "." || p == ".." || strings.HasPrefix(p, "../") || p == "/" {
			return "", false
		}
		exists, dir := c.t.stat(p)
		if !exists || (wantDir && !dir) {
			return "", false
		}
		return p, true
	}
	rel := strings.HasPrefix(cand, "./") || strings.HasPrefix(cand, "../")
	// One segment from the root ("platform") only when written after a
	// variable ("$REPO/platform") or as a folder to enter or run.
	fromRoot := func() (string, bool) {
		r := strings.TrimPrefix(cand, "./")
		lead := strings.HasPrefix(r, "/")
		r = strings.TrimLeft(r, "/")
		if !strings.Contains(path.Clean(r), "/") && !wantDir && !lead {
			return "", false
		}
		return try(r)
	}
	if !rel {
		if p, ok := fromRoot(); ok {
			return p, true
		}
	}
	for _, b := range bases {
		if b == "" || b == "." {
			continue
		}
		if p, ok := try(b + "/" + strings.TrimLeft(cand, "/")); ok {
			return p, true
		}
	}
	if rel {
		return fromRoot()
	}
	return "", false
}

var wordSep = regexp.MustCompile("[\\s'\"`=(),;|&<>:]+")
var varRef = regexp.MustCompile(`\$\{?[A-Za-z_][A-Za-z0-9_]*\}?|\$\{\{[^}]*\}\}|[{}]`)

// candidates are the words of a line that may be paths: a word with a glob
// character is skipped; of a word with variables only what follows the last
// one counts.
func candidates(text string) []string {
	var out []string
	for _, w := range wordSep.Split(text, -1) {
		if w == "" || strings.ContainsAny(w, "*?[]") {
			continue
		}
		if loc := varRef.FindAllStringIndex(w, -1); len(loc) > 0 {
			w = w[loc[len(loc)-1][1]:]
			if !strings.HasPrefix(w, "/") {
				continue
			}
		}
		w = strings.TrimRight(w, ".,")
		w = strings.TrimSuffix(w, "/...")
		w = strings.TrimRight(w, "/")
		if !strings.Contains(w, "/") || strings.Contains(w, "//") {
			continue
		}
		out = append(out, w)
	}
	return out
}

func stripGoComment(s string) string {
	var quote byte
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case quote != 0:
			if c == '\\' && quote != '`' {
				i++
			} else if c == quote {
				quote = 0
			}
		case c == '"' || c == '`' || c == '\'':
			quote = c
		case c == '/' && i+1 < len(s) && s[i+1] == '/':
			return s[:i]
		}
	}
	return s
}

// filter is the path filter of one event of a workflow.
type filter struct {
	any        bool     // the event runs on every path
	paths      []string // the paths patterns, in order
	ignore     []string // the paths-ignore patterns
	unreadable []string
}

func (f filter) runs(p string) bool {
	if f.any {
		return true
	}
	if len(f.ignore) > 0 {
		for _, g := range f.ignore {
			if strings.HasPrefix(g, "!") {
				continue
			}
			if match(g, p) {
				return false
			}
		}
		return true
	}
	in := false
	for _, g := range f.paths {
		if neg := strings.TrimPrefix(g, "!"); neg != g {
			if match(neg, p) {
				in = false
			}
			continue
		}
		if match(g, p) {
			in = true
		}
	}
	return in
}

var compiled = map[string]*regexp.Regexp{}

// match is GitHub's filter pattern: ** any characters, * any but '/'.
func match(pattern, p string) bool {
	if re, ok := compiled[pattern]; ok {
		return re.MatchString(p)
	}
	var b strings.Builder
	b.WriteString("^")
	for i := 0; i < len(pattern); i++ {
		switch {
		case strings.HasPrefix(pattern[i:], "**"):
			b.WriteString(".*")
			i++
		case pattern[i] == '*':
			b.WriteString("[^/]*")
		default:
			b.WriteString(regexp.QuoteMeta(pattern[i : i+1]))
		}
	}
	b.WriteString("$")
	re := regexp.MustCompile(b.String())
	compiled[pattern] = re
	return re.MatchString(p)
}

// line is one meaningful line: its number, indent and text.
type line struct {
	n      int
	indent int
	text   string
}

// numbered keeps every non-blank, non-comment line with its number; the text
// keeps a trailing comment (a run: line's # may be shell).
func numbered(doc string) []line {
	var out []line
	for i, raw := range strings.Split(doc, "\n") {
		t := strings.TrimRight(raw, " \t\r")
		trimmed := strings.TrimLeft(t, " ")
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		out = append(out, line{n: i + 1, indent: len(t) - len(trimmed), text: trimmed})
	}
	return out
}

// notOnPR matches an if: condition that is false on a pull request: the step
// or job runs only on a push, a tag, a schedule or by hand.
var notOnPR = regexp.MustCompile(`github\.event_name\s*==\s*'(push|schedule|workflow_dispatch|release)'|github\.event_name\s*!=\s*'pull_request'|github\.ref\s*==\s*'refs/heads/|startsWith\(\s*github\.ref\s*,\s*'refs/(tags|heads)/`)

// skippedOnPR says whether the step holding line i, or its job, carries an
// if: that is false on a pull request (a condition with || is never read so).
func skippedOnPR(ls []line, i int) bool {
	cond := func(at int) bool {
		v := strings.TrimPrefix(strings.TrimPrefix(ls[at].text, "- "), "if:")
		for _, b := range ls[at+1:] {
			if b.indent <= ls[at].indent {
				break
			}
			v += " " + b.text
		}
		return !strings.Contains(v, "||") && notOnPR.MatchString(v)
	}
	key := ls[i].indent
	if strings.HasPrefix(ls[i].text, "- ") {
		key += 2
	}
	// the step: its keys sit at the indent of this line's key. A step whose
	// own if: lets it run (always(), failure()) still never runs in a job
	// that does not run, so the job's if: is read as well.
	for j := i; j >= 0 && ls[j].indent >= key-2; j-- {
		t := ls[j].text
		if ls[j].indent == key && strings.HasPrefix(t, "if:") || ls[j].indent == key-2 && strings.HasPrefix(t, "- if:") {
			if cond(j) {
				return true
			}
			break
		}
		if ls[j].indent < key {
			// the step's own "- " line, or the job's header for a key of
			// the job itself (a called workflow's uses:).
			break
		}
	}
	for j := i + 1; j < len(ls) && ls[j].indent >= key; j++ {
		if ls[j].indent == key && strings.HasPrefix(ls[j].text, "if:") {
			if cond(j) {
				return true
			}
			break
		}
	}
	// the job: the nearest line above at the indent of the first job.
	jobs := -1
	for j, l := range ls {
		if l.indent == 0 && l.text == "jobs:" {
			jobs = j
		}
	}
	if jobs < 0 || jobs+1 >= len(ls) || i <= jobs {
		return false
	}
	ji := ls[jobs+1].indent
	h := i
	for h > jobs && ls[h].indent != ji {
		h--
	}
	return jobSkipped(ls, jobs, ji, h, cond, 0)
}

var needsSuccess = regexp.MustCompile(`needs\.([A-Za-z0-9_-]+)\.result\s*==\s*'success'`)

// jobSkipped: a job does not run on a pull request when its if: says so, or
// when a job it needs does not run and its own if: does not run it anyway
// (always(), cancelled(), failure()), or when its if: asks that a job which
// does not run succeeded.
func jobSkipped(ls []line, jobs, ji, h int, cond func(int) bool, depth int) bool {
	if h <= jobs || h+1 >= len(ls) || depth > 20 {
		return false
	}
	ki := ls[h+1].indent
	var needs, wants []string
	anyway := false
	for j := h + 1; j < len(ls) && ls[j].indent > ji; j++ {
		if ls[j].indent != ki {
			continue
		}
		t := ls[j].text
		switch {
		case strings.HasPrefix(t, "if:"):
			if cond(j) {
				return true
			}
			v := t
			for _, b := range ls[j+1:] {
				if b.indent <= ki {
					break
				}
				v += " " + b.text
			}
			anyway = strings.Contains(v, "always()") || strings.Contains(v, "cancelled()") || strings.Contains(v, "failure()")
			if !strings.Contains(v, "||") {
				// needs.<job>.result == 'success' is false when that job
				// did not run.
				for _, m := range needsSuccess.FindAllStringSubmatch(v, -1) {
					wants = append(wants, m[1])
				}
			}
		case strings.HasPrefix(t, "needs:"):
			v := strings.TrimSpace(strings.TrimPrefix(t, "needs:"))
			for _, b := range ls[j+1:] {
				if b.indent <= ki {
					break
				}
				v += "," + strings.TrimPrefix(b.text, "- ")
			}
			for _, n := range strings.FieldsFunc(v, func(r rune) bool { return strings.ContainsRune("[], ", r) }) {
				needs = append(needs, strings.Trim(n, `'"`))
			}
		}
	}
	if anyway {
		needs = wants
	}
	for _, n := range needs {
		for j := jobs + 1; j < len(ls); j++ {
			if ls[j].indent == ji && strings.Trim(ls[j].text, `'"`) == n+":" || ls[j].indent == ji && ls[j].text == n+":" {
				if jobSkipped(ls, jobs, ji, j, cond, depth+1) {
					return true
				}
				break
			}
		}
	}
	return false
}

// runBlocks returns the lines of every run: of a workflow or action that can
// run on a pull request: the inline command, or the lines of a block scalar.
func runBlocks(ls []line) [][]line {
	var out [][]line
	for i, l := range ls {
		text, key := l.text, l.indent
		if strings.HasPrefix(text, "- ") {
			text, key = strings.TrimPrefix(text, "- "), key+2
		}
		if !strings.HasPrefix(text, "run:") || skippedOnPR(ls, i) {
			continue
		}
		v := strings.TrimSpace(strings.TrimPrefix(text, "run:"))
		if v != "" && v[0] != '|' && v[0] != '>' {
			out = append(out, []line{{n: l.n, indent: l.indent, text: unquote(stripComment(v))}})
			continue
		}
		var blk []line
		for _, b := range ls[i+1:] {
			if b.indent <= key {
				break
			}
			blk = append(blk, b)
		}
		out = append(out, blk)
	}
	return out
}

// stripComment removes a YAML or shell comment: a # after a space, outside quotes.
func stripComment(s string) string {
	var quote byte
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '\'' || c == '"':
			quote = c
		case c == '#' && i > 0 && s[i-1] == ' ':
			return strings.TrimRight(s[:i], " ")
		}
	}
	return s
}

func unquote(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && (s[0] == '\'' && s[len(s)-1] == '\'' || s[0] == '"' && s[len(s)-1] == '"') {
		return s[1 : len(s)-1]
	}
	return s
}

// eventFilter reads `on:` of a workflow and the filter of one event: the
// block form (on: / event: / paths: / - pattern or paths: [a, b]), and the
// inline forms `on: event` and `on: [a, b]`. on is false when the workflow
// does not run on the event.
func eventFilter(doc, ev string) (f filter, on bool, err error) {
	var ls []line
	for _, l := range numbered(doc) {
		l.text = stripComment(l.text)
		ls = append(ls, l)
	}
	start := -1
	for i, l := range ls {
		if l.indent == 0 && (strings.HasPrefix(l.text, "on:") || strings.HasPrefix(l.text, `"on":`) || strings.HasPrefix(l.text, "'on':")) {
			start = i
			break
		}
	}
	if start < 0 {
		return filter{}, false, errors.New("no top-level on key")
	}
	inline := strings.TrimSpace(ls[start].text[strings.Index(ls[start].text, ":")+1:])
	if inline != "" {
		for _, e := range strings.Split(strings.Trim(inline, "[]"), ",") {
			if unquote(e) == ev {
				return filter{any: true}, true, nil
			}
		}
		return filter{}, false, nil
	}
	var block []line
	for _, l := range ls[start+1:] {
		if l.indent == 0 {
			break
		}
		block = append(block, l)
	}
	if len(block) == 0 {
		return filter{}, false, errors.New("on: is empty")
	}
	child := block[0].indent
	for i, l := range block {
		k, rest, isKey := strings.Cut(l.text, ":")
		if l.indent != child || !isKey || unquote(k) != ev {
			continue
		}
		var body []line
		for _, b := range block[i+1:] {
			if b.indent <= child {
				break
			}
			body = append(body, b)
		}
		if rest = strings.TrimSpace(rest); rest != "" && rest != "{}" && rest != "null" {
			return filter{}, true, fmt.Errorf("%s: %s is not read", ev, rest)
		}
		return filterOf(body), true, nil
	}
	return filter{}, false, nil
}

func filterOf(body []line) filter {
	var f filter
	if len(body) == 0 {
		f.any = true
		return f
	}
	key := body[0].indent
	have := false
	for i, l := range body {
		if l.indent != key {
			continue
		}
		k, rest, _ := strings.Cut(l.text, ":")
		var into *[]string
		switch k {
		case "paths":
			into = &f.paths
		case "paths-ignore":
			into = &f.ignore
		default:
			continue
		}
		have = true
		var items []string
		if rest = strings.TrimSpace(rest); strings.HasPrefix(rest, "[") {
			for _, g := range strings.Split(strings.Trim(rest, "[]"), ",") {
				if g = unquote(g); g != "" {
					items = append(items, g)
				}
			}
		}
		for _, item := range body[i+1:] {
			if item.indent <= key {
				break
			}
			if strings.HasPrefix(item.text, "- ") {
				items = append(items, unquote(strings.TrimPrefix(item.text, "- ")))
			}
		}
		for _, g := range items {
			if strings.ContainsAny(strings.TrimPrefix(g, "!"), "?+[]") {
				f.unreadable = append(f.unreadable, g)
				continue
			}
			*into = append(*into, g)
		}
	}
	f.any = !have
	return f
}

// say writes a line of the report; a failed write of a report cannot be
// reported anywhere else.
func say(w io.Writer, format string, args ...any) {
	_, _ = fmt.Fprintf(w, format, args...)
}
