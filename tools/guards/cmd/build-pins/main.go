// Command build-pins holds that a build's sed that rewrites a pinned line (one that
// ends with `  # <image> pin`) rewrites exactly one line of a file the build commits
// (the `paths:` of its deploy-bump step), that every marked line has such a sed, and
// that every pin a build moves is written where a release reads it: a broken pin
// otherwise shows only on main, after the merge.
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
//	P5  a built image always gets an entry in the pending file or, for the direct-pin
//	    class of the kit, its pin on main (FND-143): a marked line a sed moves is the
//	    values.yaml of <tree>/<name>/chart/ (the cut releases every chart whose content
//	    changed after its version) or a manifest of the kit (clusters/_template/), and
//	    HoldAction, the action every deploy-bump step uses, runs `release-cut hold`
//	    over its paths input and fails when the hold fails. The writer appends the
//	    held lines to release/pending and pushes the kit's direct pins to main. No
//	    pin-writing step (the sed that moves a marked line, a deploy-bump step, the
//	    hold of the action) nor its job carries a continue-on-error other than false:
//	    a failure there passes the run while the pin is never written.
//
// What it cannot see: a sed in another form, a file argument made of parts or passed
// by a caller, a pinned line without the marker, a step's if:.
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

// HoldAction is the action of every deploy-bump step; P5 reads its hold.
const HoldAction = ".github/actions/deploy-bump/action.yaml"

// chartRE reads <tree>/<name> from the values.yaml of a chart.
var chartRE = regexp.MustCompile(`^(platform|products)/([^/]+)/chart/values\.yaml$`)

// kitRE is a manifest of the kit, whose image pins main carries directly.
var kitRE = regexp.MustCompile(`^clusters/_template/.+\.ya?ml$`)

var (
	// holdRE begins the writer's command: the built release-cut, then hold.
	holdRE = regexp.MustCompile(`release-cut"?\s+hold\s`)
	// pathsRE is the array of the paths input the hold is given.
	pathsRE = regexp.MustCompile(`^paths=\(\$\{?DEPLOY_BUMP_PATHS\}?\)$`)
	// inputRE hands the paths input to the step.
	inputRE = regexp.MustCompile(`^DEPLOY_BUMP_PATHS:\s*\$\{\{\s*inputs\.paths\s*\}\}$`)
	// rcRE is the check of a hold whose exit code is kept in rc.
	rcRE = regexp.MustCompile(`^if \[ "?\$\{?rc\}?"? -ne 0 \]; then$`)
	// exitRE leaves the step with a failure.
	exitRE = regexp.MustCompile(`^exit [1-9][0-9]*$`)
)

// Sed is one in-place substitution of a workflow.
type Sed struct {
	Workflow string   // repository path of the workflow
	Line     int      // 1-based line of the sed
	Pattern  string   // the basic regular expression, as sed reads it
	Arg      string   // the file argument as written
	File     string   // repository path (or glob) of the file; "" when the argument does not resolve
	Files    []string // the files whose line the pattern matches, the ones the sed rewrites
	Tolerant int      // the line of a continue-on-error of its step or job, 0 when none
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

// Check reads the tree at root and judges every rule.
func Check(root string) ([]Sed, []Finding, error) {
	fsys := os.DirFS(root)
	entries, err := fs.ReadDir(fsys, Workflows)
	if err != nil {
		return nil, nil, err
	}
	var seds []Sed
	var findings []Finding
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
	}
	if len(seds) == 0 {
		return nil, nil, fmt.Errorf("P4 no line `%s s/…/…/\" <file>` under %s: the reader no longer reads the workflows", sedStart, Workflows)
	}
	marked, err := markedLines(fsys)
	if err != nil {
		return nil, nil, err
	}
	anyMoved := false
	for _, m := range marked {
		where := fmt.Sprintf("%s:%d", m.file, m.line)
		by := rewriters(seds, m)
		if len(by) == 0 {
			findings = append(findings, Finding{"P3", where,
				fmt.Sprintf("the marked pin line %q is rewritten by no sed of %s", strings.TrimSpace(m.text), Workflows)})
		}
		for _, s := range by {
			anyMoved = true
			if !chartRE.MatchString(m.file) && !kitRE.MatchString(m.file) {
				findings = append(findings, Finding{"P5", where, fmt.Sprintf("%s:%d moves this marked line, but %s is neither the values.yaml of a chart under platform/ or products/ nor a manifest of the kit (clusters/_template/), so no cut releases it and main does not carry it", s.Workflow, s.Line, m.file)})
			}
			if s.Tolerant != 0 {
				findings = append(findings, Finding{"P5", where, fmt.Sprintf("%s:%d moves this marked line in a step whose step or job carries continue-on-error (line %d): a failed sed passes the run and the pin is never written", s.Workflow, s.Line, s.Tolerant)})
			}
		}
	}
	if anyMoved {
		text, err := holds(fsys)
		if err != nil {
			return nil, nil, err
		}
		if text != "" {
			findings = append(findings, Finding{"P5", HoldAction, text + ": a pin a build moves then reaches neither the pending file nor main, so no cut releases it"})
		}
	}
	return seds, findings, nil
}

// holds returns "" when HoldAction runs `release-cut hold` with `-- "${paths[@]}"`,
// the array of its paths input, and fails the step when the hold fails; otherwise
// what is missing.
func holds(fsys fs.FS) (string, error) {
	data, err := fs.ReadFile(fsys, HoldAction)
	if errors.Is(err, fs.ErrNotExist) {
		return "the action is missing", nil
	}
	if err != nil {
		return "", err
	}
	ls := lines(string(data))
	input, array := false, false
	for _, l := range ls {
		t := strings.TrimSpace(l)
		input = input || inputRE.MatchString(t)
		array = array || pathsRE.MatchString(t)
	}
	for i, l := range ls {
		if t := strings.TrimSpace(l); strings.HasPrefix(t, "#") || !holdRE.MatchString(t+" ") {
			continue
		}
		if n := tolerated(ls, i); n != 0 {
			return fmt.Sprintf("the step of the release-cut hold at line %d carries continue-on-error at line %d, so a failed hold passes", i+1, n), nil
		}
		cmd, end := strings.TrimSpace(l), i
		for ; strings.HasSuffix(cmd, `\`) && end+1 < len(ls); end++ {
			cmd = strings.TrimSuffix(cmd, `\`) + " " + strings.TrimSpace(ls[end+1])
		}
		switch {
		case !strings.Contains(cmd, ` -- "${paths[@]}"`):
			return fmt.Sprintf(`the release-cut hold at line %d is not given -- "${paths[@]}"`, i+1), nil
		case !array:
			return `no line paths=(${DEPLOY_BUMP_PATHS}) makes the array the hold is given`, nil
		case !input:
			return "no env key DEPLOY_BUMP_PATHS: ${{ inputs.paths }} hands the paths input to the hold", nil
		}
		_, or, found := strings.Cut(cmd, "||")
		if !found {
			return "", nil // set -e fails the step with the hold
		}
		if !strings.HasPrefix(strings.TrimSpace(or), "rc=$?") {
			return fmt.Sprintf("the release-cut hold at line %d goes on after a failure (||%s)", i+1, or), nil
		}
		for j := end + 1; j < len(ls); j++ {
			if !rcRE.MatchString(strings.TrimSpace(ls[j])) {
				continue
			}
			for k := j + 1; k < len(ls) && strings.TrimSpace(ls[k]) != "fi"; k++ {
				if exitRE.MatchString(strings.TrimSpace(ls[k])) {
					return "", nil
				}
			}
		}
		return fmt.Sprintf(`the release-cut hold at line %d keeps its exit code in rc, but no if [ "${rc}" -ne 0 ] below it exits with a failure`, i+1), nil
	}
	return "the action runs no release-cut hold", nil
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
		if strings.TrimPrefix(t, "- ") == "uses: ./.github/actions/deploy-bump" {
			if n := tolerated(ls, i); n != 0 {
				findings = append(findings, Finding{"P5", fmt.Sprintf("%s:%d", wf, i+1), fmt.Sprintf("this deploy-bump step or its job carries continue-on-error (line %d): a failed hold passes the run, so the pin reaches neither the pending file nor main", n)})
			}
			continue
		}
		if !strings.HasPrefix(t, sedStart+"s/") {
			continue
		}
		where := fmt.Sprintf("%s:%d", wf, i+1)
		s, err := parseSed(t)
		if err != nil {
			findings = append(findings, Finding{"P1", where, err.Error()})
			continue
		}
		s.Workflow, s.Line, s.Tolerant = wf, i+1, tolerated(ls, i)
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

// item reports whether a line begins an element of a YAML list.
func item(l string) bool { return strings.HasPrefix(strings.TrimSpace(l), "- ") }

// tolerated returns the 1-based line of a continue-on-error other than false in a
// mapping that holds line i (its step, or the job of its steps), or 0. Such a step's
// failure passes the run.
func tolerated(ls []string, i int) int {
	level, inItem := indent(ls[i])+1, false
	for j := i; j >= 0; j-- {
		t := strings.TrimSpace(ls[j])
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		in := indent(ls[j])
		// An ancestor sits left of the line below it; the key of a list written
		// flush with its items sits at the items' own indent.
		if in >= level && (!inItem || in != level || item(ls[j])) {
			continue
		}
		level, inItem = in, item(ls[j])
		key := in
		if inItem {
			key += 2
		}
		if n := coeIn(ls, j, key); n != 0 {
			return n
		}
	}
	return 0
}

// coeIn returns the 1-based line of a continue-on-error other than false among the
// keys at indent key of the mapping that holds line a, or 0.
func coeIn(ls []string, a, key int) int {
	lo := a
	for (!item(ls[lo]) || indent(ls[lo])+2 != key) && lo > 0 {
		p := ls[lo-1]
		if t := strings.TrimSpace(p); t != "" && !strings.HasPrefix(t, "#") && indent(p) < key && (!item(p) || indent(p)+2 != key) {
			break
		}
		lo--
	}
	for k := lo; k < len(ls); k++ {
		t := strings.TrimSpace(ls[k])
		if k > a && t != "" && !strings.HasPrefix(t, "#") && indent(ls[k]) < key {
			break
		}
		if k > lo && item(ls[k]) && indent(ls[k])+2 == key {
			break // the next element of the list
		}
		at := indent(ls[k])
		if item(ls[k]) {
			at, t = at+2, strings.TrimSpace(strings.TrimPrefix(t, "- "))
		}
		v, ok := strings.CutPrefix(t, "continue-on-error:")
		if !ok || at != key {
			continue
		}
		v, _, _ = strings.Cut(v, " #")
		if strings.Trim(strings.TrimSpace(v), `"'`) != "false" {
			return k + 1
		}
	}
	return 0
}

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
	seds, findings, err := Check(*root)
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
	say(stdout, "build-pins: ok — %d sed(s) each rewrite exactly one line of a file their build commits, every marked pin line has one, and %s holds every pin moved for the cut (or main, for the kit)\n", len(seds), HoldAction)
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
