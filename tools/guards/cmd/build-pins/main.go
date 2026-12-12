// Command build-pins holds that a build's sed that rewrites a pinned line (one that
// ends with `  # <image> pin`) rewrites exactly one line of a file the build commits
// (the `paths:` of its deploy-bump step), that every marked line has such a sed, and
// that the chart whose marked line a build moves is released by that build: a broken
// pin otherwise shows only on main, after the merge.
//
// The sed's file is a literal path, a variable the workflow assigns before the sed
// (NAME=path or an env key NAME: path), or an unquoted glob under the shell's rule (a
// * never crosses a /). The pattern is the sed's basic regular expression as the shell
// hands it over.
//
// Rules, each shown to fail by main_test.go:
//
//	P1  each sed's pattern matches exactly one line of its file, or across every file
//	    its glob reaches (a second marked line in another chart would move unasked);
//	P2  each file the sed rewrites is named or globbed in a deploy-bump `paths:`;
//	P3  every marked value line of a YAML file (docs/ excluded) is matched by a sed
//	    whose file or glob holds it;
//	P4  at least one such sed exists (none is exit 2, never a pass);
//	P5  a marked line a sed moves is the values.yaml of <tree>/<name>/chart/, and the
//	    workflow, below the sed, runs `gh workflow run blueprint-release.yaml` with
//	    `-f blueprint=<name>` (or a variable a `grep -l` of a glob holding the file
//	    assigns) and `-f tree=<tree>` (no tree is platform): the move is
//	    committed with a token that starts no workflow, so without the dispatch the
//	    pin never publishes. Deferred is left to its next release and only shrinks.
//
// What it cannot see: a sed or a dispatch in another form, a file argument made of
// parts or passed by a caller, a pinned line without the marker, and a step's if:.
//
// Usage (from tools/guards): go run ./cmd/build-pins [--root <repository root>]
// Exit 0 when every rule holds, 1 when one does not, 2 when the tree cannot be read.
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

// Workflows is the folder whose YAML files are read for seds.
const Workflows = ".github/workflows"

// Deferred names, for P5, the charts whose marked line a build moved without
// releasing the chart before P5 existed, each with the workflow that moves it: their
// pin reaches a Sovereign with the chart's next release, as those workflows say.
var Deferred = map[string]string{
	"platform/postgres/chart/values.yaml":               ".github/workflows/build-capability-probe.yaml",
	"platform/self-sovereign-cutover/chart/values.yaml": ".github/workflows/build-sovereign-ops.yaml",
	"platform/cilium/chart/values.yaml":                 ".github/workflows/build-sovereign-ops.yaml",
}

// dispatch is one `gh workflow run blueprint-release.yaml` of a workflow.
type dispatch struct {
	line                  int
	blueprint, tree, glob string // glob: the blueprint is read from the marked files of it
}

// pinnedRE reads NAME and the glob of `NAME="$(grep -l '  # <x> pin$' <glob> | cut -d/ -f2)"`.
var pinnedRE = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]*)="\$\(grep -l '  # [a-z0-9][a-z0-9-]* pin\$' (\S+) \| cut -d/ -f2\)"$`)

// releaseRun begins the command P5 reads.
const releaseRun = "gh workflow run blueprint-release.yaml"

// chartRE reads <tree>/<name> from the values.yaml of a chart.
var chartRE = regexp.MustCompile(`^(platform|products)/([^/]+)/chart/values\.yaml$`)

// Sed is one in-place substitution of a workflow.
type Sed struct {
	Workflow string   // repository path of the workflow
	Line     int      // 1-based line of the sed
	Pattern  string   // the basic regular expression, as sed reads it
	Arg      string   // the file argument as written
	File     string   // repository path (or glob) of the file; "" when the argument does not resolve
	Files    []string // the files whose line the pattern matches, the ones the sed rewrites
	re       *regexp.Regexp
}

// Finding is one broken rule.
type Finding struct {
	Rule  string
	Where string
	Text  string
}

func (f Finding) String() string { return f.Rule + " " + f.Where + ": " + f.Text }

var (
	assignRE = regexp.MustCompile(`^(?:export )?([A-Za-z_][A-Za-z0-9_]*)=("[^"$\s]*"|[^"$\s]*)$`)
	envKeyRE = regexp.MustCompile(`^([A-Z_][A-Z0-9_]*): ("[^"$\s]*"|[^"$\s]*)$`)
	varRE    = regexp.MustCompile(`^\$(?:\{([A-Za-z_][A-Za-z0-9_]*)\}|([A-Za-z_][A-Za-z0-9_]*))$`)
	envRefRE = regexp.MustCompile(`^\$\{\{\s*env\.([A-Za-z_][A-Za-z0-9_]*)\s*\}\}$`)
	stepRE   = regexp.MustCompile(`^\s*- [a-z-]+:`)
	markerRE = regexp.MustCompile(`^\s*[^#\s].*\S  # [a-z0-9][a-z0-9-]* pin$`)
)

const sedStart = `sed -i "`

// assignment is one NAME=path or NAME: path of a workflow.
type assignment struct {
	line  int
	name  string
	value string
}

// Check reads the tree at root and judges every rule; deferred is the list P5 leaves
// (Deferred for the repository).
func Check(root string, deferred map[string]string) ([]Sed, []Finding, error) {
	fsys := os.DirFS(root)
	entries, err := fs.ReadDir(fsys, Workflows)
	if err != nil {
		return nil, nil, err
	}
	var seds []Sed
	var findings []Finding
	dispatches := map[string][]dispatch{}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".yaml") && !strings.HasSuffix(name, ".yml") {
			continue
		}
		wf := path.Join(Workflows, name)
		data, err := fs.ReadFile(fsys, wf)
		if err != nil {
			return nil, nil, err
		}
		ls := lines(string(data))
		s, f := workflow(fsys, wf, ls)
		seds = append(seds, s...)
		findings = append(findings, f...)
		dispatches[wf] = releaseDispatches(ls)
	}
	if len(seds) == 0 {
		return nil, nil, fmt.Errorf("P4 no line `%s s/…/…/\" <file>` under %s: the reader no longer reads the workflows", sedStart, Workflows)
	}
	marked, err := markedLines(fsys)
	if err != nil {
		return nil, nil, err
	}
	moved := map[string]bool{} // "<workflow> <file>" of each deferred chart still moved
	for _, m := range marked {
		where := fmt.Sprintf("%s:%d", m.file, m.line)
		by := rewriters(seds, m)
		if len(by) == 0 {
			findings = append(findings, Finding{"P3", where,
				fmt.Sprintf("the marked pin line %q is rewritten by no sed of %s", strings.TrimSpace(m.text), Workflows)})
		}
		for _, s := range by {
			if deferred[m.file] == s.Workflow {
				moved[s.Workflow+" "+m.file] = true
				continue
			}
			if text := released(m.file, s, dispatches[s.Workflow]); text != "" {
				findings = append(findings, Finding{"P5", where, text})
			}
		}
	}
	for _, file := range sortedKeys(deferred) {
		if !moved[deferred[file]+" "+file] {
			findings = append(findings, Finding{"P5", deferred[file],
				fmt.Sprintf("Deferred names %s, whose marked line this workflow no longer moves: drop the entry", file)})
		}
	}
	return seds, findings, nil
}

// released returns "" when the workflow of a sed dispatches the release of the chart
// of a file it moves, below the sed, and otherwise what is missing.
func released(file string, s Sed, ds []dispatch) string {
	c := chartRE.FindStringSubmatch(file)
	if c == nil {
		return fmt.Sprintf("%s:%d moves this marked line, but %s is not the values.yaml of a chart under platform/ or products/, so no release publishes it", s.Workflow, s.Line, file)
	}
	for _, d := range ds {
		inGlob, _ := path.Match(d.glob, file)
		if d.line > s.Line && (d.blueprint == c[2] || inGlob) && d.tree == c[1] {
			return ""
		}
	}
	return fmt.Sprintf("%s:%d moves this marked line, but no `%s -f blueprint=%s -f tree=%s` follows it in %s: the move is committed with a token that starts no workflow, so the moved pin never publishes", s.Workflow, s.Line, releaseRun, c[2], c[1], s.Workflow)
}

// releaseDispatches reads every `gh workflow run blueprint-release.yaml` of a
// workflow, with the lines a trailing \ continues it onto.
func releaseDispatches(ls []string) []dispatch {
	var out []dispatch
	for i, l := range ls {
		t := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(l), "- "), "run: ")
		if !strings.HasPrefix(t, releaseRun) {
			continue
		}
		cmd := t
		for j := i; strings.HasSuffix(strings.TrimSpace(ls[j]), `\`) && j+1 < len(ls); j++ {
			cmd += " " + strings.TrimSpace(ls[j+1])
		}
		d := dispatch{line: i + 1, tree: "platform"}
		words := strings.Fields(cmd)
		for k := 0; k+1 < len(words); k++ {
			if words[k] != "-f" {
				continue
			}
			if v, ok := strings.CutPrefix(words[k+1], "blueprint="); ok {
				d.blueprint = v
			} else if v, ok := strings.CutPrefix(words[k+1], "tree="); ok {
				d.tree = v
			}
		}
		if v := varRE.FindStringSubmatch(strings.Trim(d.blueprint, `"`)); v != nil {
			for j := i - 1; j >= 0 && d.glob == ""; j-- {
				if a := pinnedRE.FindStringSubmatch(strings.TrimSpace(ls[j])); a != nil && a[1] == v[1]+v[2] {
					d.glob = a[2]
				}
			}
		}
		out = append(out, d)
	}
	return out
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// workflow reads the seds of one workflow and judges P1 and P2 for each.
func workflow(fsys fs.FS, wf string, ls []string) ([]Sed, []Finding) {
	var assigns []assignment
	for i, l := range ls {
		t := strings.TrimSpace(l)
		if m := assignRE.FindStringSubmatch(t); m != nil {
			assigns = append(assigns, assignment{i + 1, m[1], strings.Trim(m[2], `"`)})
		} else if m := envKeyRE.FindStringSubmatch(t); m != nil {
			assigns = append(assigns, assignment{i + 1, m[1], strings.Trim(m[2], `"`)})
		}
	}
	committed := committedPaths(ls, assigns)
	var seds []Sed
	var findings []Finding
	for i, l := range ls {
		t := strings.TrimSpace(l)
		if !strings.HasPrefix(t, sedStart+"s/") {
			continue
		}
		where := fmt.Sprintf("%s:%d", wf, i+1)
		s, err := parseSed(t)
		if err != nil {
			findings = append(findings, Finding{"P1", where, err.Error()})
			continue
		}
		s.Workflow, s.Line = wf, i+1
		s.File = resolve(s.Arg, i+1, assigns)
		if s.File == "" {
			seds = append(seds, s)
			findings = append(findings, Finding{"P1", where, fmt.Sprintf("the file argument %s is neither a path, an unquoted glob nor a variable the workflow assigns a path before it", s.Arg)})
			continue
		}
		if !isGlob(s.File) {
			n, err := count(fsys, s.File, s.re)
			if err != nil {
				findings = append(findings, Finding{"P1", where, fmt.Sprintf("the file %s cannot be read: %v", s.File, err)})
			} else if n != 1 {
				findings = append(findings, Finding{"P1", where, fmt.Sprintf("the pattern %s matches %d lines of %s, not exactly one", s.Pattern, n, s.File)})
			} else {
				s.Files = []string{s.File}
			}
			if !covered(committed, s.File) {
				findings = append(findings, Finding{"P2", where, fmt.Sprintf("%s is not in the paths: of a deploy-bump step of %s, so the rewrite never reaches main", s.File, wf)})
			}
			seds = append(seds, s)
			continue
		}
		reached, err := fs.Glob(fsys, s.File)
		if err != nil || len(reached) == 0 {
			findings = append(findings, Finding{"P1", where, fmt.Sprintf("the glob %s reaches no file", s.File)})
		}
		total := 0
		var hits []string
		for _, f := range reached {
			n, err := count(fsys, f, s.re)
			if err != nil {
				findings = append(findings, Finding{"P1", where, fmt.Sprintf("the file %s cannot be read: %v", f, err)})
				continue
			}
			if n == 0 {
				continue
			}
			total += n
			hits = append(hits, fmt.Sprintf("%s (%d)", f, n))
			s.Files = append(s.Files, f)
			if !covered(committed, f) {
				findings = append(findings, Finding{"P2", where, fmt.Sprintf("%s, which the glob %s reaches, is not in the paths: of a deploy-bump step of %s, so the rewrite never reaches main", f, s.File, wf)})
			}
		}
		switch {
		case len(reached) > 0 && total == 0:
			findings = append(findings, Finding{"P1", where, fmt.Sprintf("the pattern %s matches no line of the %d file(s) the glob %s reaches", s.Pattern, len(reached), s.File)})
		case total > 1:
			findings = append(findings, Finding{"P1", where, fmt.Sprintf("the pattern %s matches %d lines across the files the glob %s reaches, not exactly one: %s", s.Pattern, total, s.File, strings.Join(hits, ", "))})
		}
		seds = append(seds, s)
	}
	return seds, findings
}

// count returns how many lines of a file the pattern matches.
func count(fsys fs.FS, file string, re *regexp.Regexp) (int, error) {
	data, err := fs.ReadFile(fsys, file)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, l := range lines(string(data)) {
		if re.MatchString(l) {
			n++
		}
	}
	return n, nil
}

// isGlob reports whether a path holds a character the shell expands as a glob.
func isGlob(p string) bool { return strings.ContainsAny(p, "*?[") }

// covered reports whether a file is one the commit names: the path itself, or a
// glob of the paths that matches it under the shell's rule (git's pathspec, whose
// * also crosses a /, matches every such file too).
func covered(committed map[string]bool, file string) bool {
	if committed[file] {
		return true
	}
	for p := range committed {
		if !isGlob(p) {
			continue
		}
		if ok, err := path.Match(p, file); err == nil && ok {
			return true
		}
	}
	return false
}

// parseSed reads `sed -i "s/<pattern>/<replacement>/<flags>" <file>`.
func parseSed(t string) (Sed, error) {
	body, rest, err := shellQuoted(t[len(sedStart):])
	if err != nil {
		return Sed{}, err
	}
	arg := strings.TrimSpace(rest)
	if arg == "" || strings.ContainsAny(arg, " \t") {
		return Sed{}, fmt.Errorf("the sed names not one file argument: %q", rest)
	}
	pattern, ok := field(body[len("s/"):])
	if !ok {
		return Sed{}, fmt.Errorf("the substitution %q has no closing delimiter after its pattern", body)
	}
	if strings.Contains(pattern, "${") || strings.Contains(pattern, "$(") {
		return Sed{}, fmt.Errorf("the pattern %q is built from the shell, not literal", pattern)
	}
	expr, err := bre(pattern)
	if err != nil {
		return Sed{}, fmt.Errorf("the pattern %q: %v", pattern, err)
	}
	re, err := regexp.Compile(expr)
	if err != nil {
		return Sed{}, fmt.Errorf("the pattern %q: %v", pattern, err)
	}
	return Sed{Pattern: pattern, Arg: arg, re: re}, nil
}

// shellQuoted reads the inside of a double-quoted shell word that s begins after its
// opening quote; it returns the word as the shell hands it over and the rest of s.
func shellQuoted(s string) (string, string, error) {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		switch c := s[i]; c {
		case '"':
			return b.String(), s[i+1:], nil
		case '\\':
			if i+1 < len(s) && strings.IndexByte("\"$\\`", s[i+1]) >= 0 {
				i++
				b.WriteByte(s[i])
			} else {
				b.WriteByte(c)
			}
		default:
			b.WriteByte(c)
		}
	}
	return "", "", errors.New("the sed's double-quoted script has no closing quote on its line")
}

// field returns s up to its first '/' that no backslash escapes.
func field(s string) (string, bool) {
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case '/':
			return s[:i], true
		}
	}
	return "", false
}

// bre turns a POSIX basic regular expression (with the GNU \+ \? \|) into Go syntax.
func bre(p string) (string, error) {
	var b strings.Builder
	for i := 0; i < len(p); i++ {
		c := p[i]
		switch {
		case c == '\\':
			if i+1 == len(p) {
				return "", errors.New("a trailing backslash")
			}
			i++
			n := p[i]
			switch {
			case strings.IndexByte("{}()+?|", n) >= 0:
				b.WriteByte(n)
			case n >= '1' && n <= '9':
				return "", fmt.Errorf("a back reference \\%c", n)
			default:
				b.WriteString(regexp.QuoteMeta(string(n)))
			}
		case c == '[':
			j := i + 1
			if j < len(p) && p[j] == '^' {
				j++
			}
			if j < len(p) && p[j] == ']' {
				j++
			}
			k := strings.IndexByte(p[j:], ']')
			if k < 0 {
				return "", errors.New("an unclosed bracket expression")
			}
			b.WriteString(strings.ReplaceAll(p[i:j+k+1], `\`, `\\`))
			i = j + k
		case c == '^' && i == 0, c == '$' && i == len(p)-1:
			b.WriteByte(c)
		case c == '*' && (i == 0 || i == 1 && p[0] == '^'):
			b.WriteString(`\*`)
		case strings.IndexByte("{}()+?|^$", c) >= 0:
			b.WriteByte('\\')
			b.WriteByte(c)
		default:
			b.WriteByte(c)
		}
	}
	return b.String(), nil
}

// resolve returns the repository path (or the unquoted glob) a sed's file argument
// names, or "".
func resolve(arg string, line int, assigns []assignment) string {
	a := strings.Trim(arg, `"`)
	if m := varRE.FindStringSubmatch(a); m != nil {
		name := m[1] + m[2]
		v := ""
		for _, as := range assigns {
			if as.line < line && as.name == name {
				v = as.value
			}
		}
		if isGlob(v) {
			return ""
		}
		return clean(v)
	}
	if strings.ContainsAny(a, "$`'") || (isGlob(a) && a != arg) {
		return ""
	}
	return clean(a)
}

func clean(p string) string {
	if p == "" || strings.ContainsAny(p, "$`") {
		return ""
	}
	return path.Clean(strings.TrimPrefix(p, "./"))
}

// committedPaths returns the files the deploy-bump steps of a workflow commit.
func committedPaths(ls []string, assigns []assignment) map[string]bool {
	env := map[string]string{}
	for _, as := range assigns {
		env[as.name] = as.value
	}
	out := map[string]bool{}
	for i, l := range ls {
		if strings.TrimPrefix(strings.TrimSpace(l), "- ") != "uses: ./.github/actions/deploy-bump" {
			continue
		}
		for j := i + 1; j < len(ls) && !stepRE.MatchString(ls[j]); j++ {
			t := strings.TrimSpace(ls[j])
			if !strings.HasPrefix(t, "paths:") {
				continue
			}
			var words []string
			inline := strings.TrimSpace(strings.TrimPrefix(t, "paths:"))
			if inline != "" && inline[0] != '|' && inline[0] != '>' {
				words = strings.Fields(inline)
			} else {
				ind := indent(ls[j])
				for k := j + 1; k < len(ls) && (strings.TrimSpace(ls[k]) == "" || indent(ls[k]) > ind); k++ {
					words = append(words, strings.Fields(ls[k])...)
				}
			}
			for _, w := range joinEnvRefs(words) {
				w = strings.Trim(w, `"'`)
				if m := envRefRE.FindStringSubmatch(w); m != nil {
					w = env[m[1]]
				}
				if c := clean(w); c != "" {
					out[c] = true
				}
			}
			break
		}
	}
	return out
}

// joinEnvRefs puts back together a ${{ env.NAME }} that splitting on spaces cut apart.
func joinEnvRefs(words []string) []string {
	var out []string
	for i := 0; i < len(words); i++ {
		w := words[i]
		if w == "${{" {
			for i+1 < len(words) {
				i++
				w += " " + words[i]
				if words[i] == "}}" {
					break
				}
			}
		}
		out = append(out, w)
	}
	return out
}

func indent(l string) int { return len(l) - len(strings.TrimLeft(l, " ")) }

// mark is one line that ends with a pin marker.
type mark struct {
	file string
	line int
	text string
}

// markedLines returns every value line of a YAML file of the repository (outside
// .git, docs and node_modules) that ends with `  # <name> pin`.
func markedLines(fsys fs.FS) ([]mark, error) {
	var out []mark
	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "docs", "node_modules":
				return fs.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, ".yaml") && !strings.HasSuffix(p, ".yml") {
			return nil
		}
		data, err := fs.ReadFile(fsys, p)
		if err != nil {
			return err
		}
		if !strings.Contains(string(data), " pin") {
			return nil
		}
		for i, l := range lines(string(data)) {
			if markerRE.MatchString(l) {
				out = append(out, mark{p, i + 1, l})
			}
		}
		return nil
	})
	sort.Slice(out, func(i, j int) bool {
		if out[i].file != out[j].file {
			return out[i].file < out[j].file
		}
		return out[i].line < out[j].line
	})
	return out, err
}

// rewriters returns the seds whose pattern matches the marked line in its file, or
// in a file their glob reaches.
func rewriters(seds []Sed, m mark) []Sed {
	var out []Sed
	for _, s := range seds {
		if s.File == "" || s.re == nil || !s.re.MatchString(m.text) {
			continue
		}
		if s.File == m.file {
			out = append(out, s)
		} else if ok, err := path.Match(s.File, m.file); err == nil && ok && isGlob(s.File) {
			out = append(out, s)
		}
	}
	return out
}

// lines splits a file into its lines as sed reads them (no empty line after the last
// newline).
func lines(s string) []string {
	s = strings.TrimSuffix(s, "\n")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

func repositoryRoot() (string, error) {
	out, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return "", fmt.Errorf("find the repository root with git: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}

func run(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("build-pins", flag.ContinueOnError)
	flags.SetOutput(stderr)
	root := flags.String("root", "", "repository root (default: the root Git reports)")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *root == "" {
		r, err := repositoryRoot()
		if err != nil {
			say(stderr, "build-pins: %v\n", err)
			return 2
		}
		*root = r
	}
	seds, findings, err := Check(*root, Deferred)
	if err != nil {
		say(stderr, "build-pins: cannot read the tree: %v\n", err)
		return 2
	}
	for _, f := range findings {
		say(stdout, "%s\n", f)
	}
	if len(findings) > 0 {
		say(stdout, "build-pins: FAIL — %d finding(s) over %d sed(s) of %s\n", len(findings), len(seds), Workflows)
		return 1
	}
	for _, s := range seds {
		say(stdout, "%s:%d rewrites one line of %s\n", s.Workflow, s.Line, strings.Join(s.Files, ", "))
	}
	say(stdout, "build-pins: ok — %d sed(s) each rewrite exactly one line of a file their build commits, every marked pin line has one, and every chart a build moves a pin of is released by it (%d deferred)\n", len(seds), len(Deferred))
	return 0
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// say writes one line of the report; a failed write cannot change the verdict, which
// is the exit code.
func say(w io.Writer, format string, args ...any) {
	_, _ = fmt.Fprintf(w, format, args...)
}
