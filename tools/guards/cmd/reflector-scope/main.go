// Command reflector-scope is the secret guard G6: no Secret is newly mirrored into every
// namespace, and no chart newly uses the legacy cluster-wide secret store.
//
// The reflector copies a Secret with the annotation reflection-auto-enabled into the
// namespaces its annotation reflection-auto-namespaces lists, and one with reflection-allowed
// into a namespace of its list reflection-allowed-namespaces that asks for a copy; an empty
// list, and no list at all, mean every namespace. A finding is one line of:
//
//   - a list that is empty or holds a pattern (.* or [a-z]);
//   - a mark (reflection-auto-enabled set to anything but false) without a list beside it: on
//     the same line, in the same shell statement, or as a sibling key in the same block. The
//     annotations an operator hands on to its Secrets (inheritedMetadata) are read the same
//     way. A value the guard cannot read, a template or a variable, may be true and counts; a
//     list that a template writes only under a further condition is no list;
//   - outside Go code, the same of reflection-allowed and its list. The namespaces of the
//     Organizations are made at run time, so a pattern is a list here, unless it admits a
//     namespace of the platform (the placement table of the kit) or the guard cannot read it.
//     A Secret whose automatic copies are a finding is not counted a second time;
//   - in an own chart template that declares an ExternalSecret or a PushSecret, a name: line
//     that names the store vault-region1.
//
// The first three are read in infra/, clusters/, the templates and the values files of the own
// charts and the Go code without its tests, the last in the own chart templates; comments are
// left out. A chart in a charts/ folder is a vendored one, not an own one. An operation of a
// JSON patch that names an annotation by its path (a JSON pointer) is read like the annotation;
// its list is another operation of the same patch on the same object.
//
// The guard reads lines, not rendered charts. In Go code it does not judge reflection-allowed:
// the one writer there marks a ConfigMap of public certificates that any namespace may copy.
//
// The allow-list scripts/secret-guard-baselines/check-reflector-scope.txt holds one path:count
// line per file. A count that rises and a path that is not listed fail; a count that falls
// passes, and the line to change or delete is printed. The list may only shrink.
//
// With --count <path> or --list <path> it prints the number of findings, or path:count per
// file, under that path and judges nothing.
//
// Exit 0: nothing above the allow-list. Exit 1: a finding above it. Exit 2: wrong arguments,
// or the tree or the allow-list cannot be read.
package main

import (
	"bytes"
	"cmp"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const (
	title     = "G6: no new wide reflector scope and no new use of the legacy cluster-wide store"
	allowFile = "scripts/secret-guard-baselines/check-reflector-scope.txt"
	placement = "clusters/_template/bootstrap-kit/placement.yaml"
)

// scope is one way the reflector copies: the annotation that allows it, and its list.
type scope struct{ mark, list, value *regexp.Regexp }

func newScope(mark, list string) scope {
	return scope{
		mark:  regexp.MustCompile("(?i)" + mark + "(?:\\\\?[\"'`])?\\]?"),
		list:  regexp.MustCompile(list),
		value: regexp.MustCompile(list + `\\?"?\]?\s*[:=]\s*(.*)$`),
	}
}

var (
	automatic = newScope("reflection-auto-enabled", "reflection-auto-namespaces")
	onRequest = newScope("reflection-allowed", "reflection-allowed-namespaces")

	// What follows the name decides whether it sets the mark: a key or an assignment, a pair
	// of a template dict in Go, or a pair of a template dict in a chart.
	assigned  = regexp.MustCompile(`^\s*[:=]\s*`)
	turnedOff = regexp.MustCompile("(?i)^(?:\\\\?[\"'`]?false\\b|\\\\?[\"']{2}|#|$)")
	pairOn    = regexp.MustCompile("(?i)^(?:,\\s*\\\\?[\"'`]?true\\b|\\s+(?:[\"'`]true\\b|[$(]))")

	emptyPair = regexp.MustCompile("^[\"'`]?\\s+(?:\"\"|'')")

	// An entry of a list: a name, or a pattern, before which a lookahead may refuse names.
	plainName = regexp.MustCompile(`^[a-z0-9-]+$`)
	refusing  = regexp.MustCompile(`^\(\?!\(\?:([a-z0-9|-]+)\)\$\)(.+)$`)
	namespace = regexp.MustCompile(`\bnamespace:\s*"?([a-z0-9][a-z0-9-]*)`)

	// The parts of an operation of a JSON patch, in YAML, in JSON and in a string of either.
	pointer = regexp.MustCompile("([^\\s\"'`\\\\]*~1reflection-(?:auto-enabled|auto-namespaces|allowed-namespaces|allowed))(?:[^\\w-]|$)")
	opName  = regexp.MustCompile("(?i)(?:^|[\\s,\"'`-])op\\\\?[\"'`]?\\s*:\\s*\\\\?[\"'`]?(\\w+)")
	opValue = regexp.MustCompile("(?i)(?:^|[\\s,\"'`-])value\\\\?[\"'`]?\\s*:\\s*(.*)$")
	opKey   = regexp.MustCompile("(?i)(?:^|[\\s,\"'`-])(?:op|path|value)\\\\?[\"'`]?\\s*:")
	opens   = regexp.MustCompile(`\[\s*(?:\{|$)`)
	filled  = regexp.MustCompile(`\{\{.*?\}\}|\$\{[^{}]*\}`) // a template or a variable, not a brace of JSON
	hide    = strings.NewReplacer("{", "\x01", "}", "\x02")
	show    = strings.NewReplacer("\x01", "{", "\x02", "}")

	control     = regexp.MustCompile(`(?:\{\{-?|%\{~?)\s*(if|with|range|for|else|end|endif|endfor)\b`)
	commentOpen = regexp.MustCompile(`\{\{-?\s*/\*`)
	quotes      = strings.NewReplacer(`"`, "", "'", "", "`", "")

	storeKind   = regexp.MustCompile(`^\s*kind:\s*(ExternalSecret|PushSecret)\s*$`)
	legacyStore = regexp.MustCompile(`^\s*(-\s+)?name:.*vault-region1`)
	allowLine   = regexp.MustCompile(`^([^:\s]+):([1-9][0-9]*)$`)
)

func isComment(line string) bool {
	s := strings.TrimSpace(line)
	return strings.HasPrefix(s, "#") || strings.HasPrefix(s, "//")
}

// skipped says for each line whether it is a comment, or part of a template comment.
func skipped(lines []string) []bool {
	out := make([]bool, len(lines))
	inside := false
	for i, l := range lines {
		out[i] = inside || isComment(l)
		if inside {
			inside = !strings.Contains(l, "*/")
		} else if at := commentOpen.FindStringIndex(l); at != nil {
			out[i] = true
			inside = !strings.Contains(l[at[1]:], "*/")
		}
	}
	return out
}

// markAt gives the place in the line where the mark is set, or -1.
func (s scope) markAt(line string) int {
	for _, at := range s.mark.FindAllStringIndex(line, -1) {
		rest := line[at[1]:]
		if pairOn.MatchString(rest) {
			return at[0]
		}
		a := assigned.FindString(rest)
		if a == "" || strings.HasPrefix(rest[len(a):], "=") { // == compares, it sets nothing
			continue
		}
		if !turnedOff.MatchString(rest[len(a):]) {
			return at[0]
		}
	}
	return -1
}

// listAt gives the place in the line that names the list of namespaces, or -1. A dict pair
// with an empty string is no list.
func (s scope) listAt(line string) int {
	for _, at := range s.list.FindAllStringIndex(line, -1) {
		if !emptyPair.MatchString(line[at[1]:]) {
			return at[0]
		}
	}
	return -1
}

func indent(line string) int { return len(line) - len(strings.TrimLeft(line, " \t")) }

// continues says that a shell statement goes on after this line.
func continues(line string) bool { return strings.HasSuffix(strings.TrimRight(line, " \t\r"), `\`) }

// beside gives the lines that stand with place at of line i (the same line, the same shell
// statement, or a key of the same block) and for which place finds something.
func beside(lines []string, skip []bool, i, at int, place func(string) int) []int {
	if place(lines[i]) >= 0 {
		return []int{i}
	}
	start, end := i, i
	for start > 0 && continues(lines[start-1]) {
		start--
	}
	for end+1 < len(lines) && continues(lines[end]) {
		end++
	}
	if start == end {
		return append(siblings(lines, skip, i, at, 1, place), siblings(lines, skip, i, at, -1, place)...)
	}
	var found []int
	for j := start; j <= end; j++ {
		if place(lines[j]) >= 0 {
			found = append(found, j)
		}
	}
	return found
}

// siblings looks from line i in one direction for keys of the same block.
func siblings(lines []string, skip []bool, i, at, step int, place func(string) int) []int {
	// What stands before the name is the indent, and in Go the map it is written to.
	own := quotes.Replace(lines[i][:at])
	var found []int
	depth := 0 // template conditions between the mark and line j
	for j := i + step; j >= 0 && j < len(lines); j += step {
		l := lines[j]
		text := strings.TrimSpace(l)
		if text == "" || skip[j] {
			continue
		}
		if strings.HasPrefix(text, "{{") || strings.HasPrefix(text, "%{") {
			depth = depthAfter(l, depth, step)
			continue
		}
		if indent(l) < indent(lines[i]) || text == "---" {
			break
		}
		if n := place(l); n >= 0 && depth == 0 && quotes.Replace(l[:n]) == own {
			found = append(found, j)
		}
	}
	return found
}

// depthAfter follows the conditions a template line opens and closes, read in the direction step.
func depthAfter(line string, depth, step int) int {
	words := control.FindAllStringSubmatch(line, -1)
	if step < 0 {
		slices.Reverse(words)
	}
	for _, w := range words {
		ends := strings.HasPrefix(w[1], "end")
		switch {
		case w[1] == "else":
			depth = max(depth, 1) // the other branch of the mark's own condition
		case ends == (step < 0):
			depth++
		default:
			depth = max(depth-1, 0)
		}
	}
	return depth
}

// wideCopies gives the lines, counted from 0, that let the reflector copy into every namespace.
// platform holds the namespaces a pattern in a list of copies on request may not admit; without
// any, only the automatic copies are judged.
func wideCopies(lines []string, platform []string) []int {
	found := map[int]bool{}
	skip := skipped(lines)
	for i, l := range lines {
		if isComment(l) {
			continue
		}
		if at := automatic.markAt(l); at >= 0 && !skip[i] && len(beside(lines, skip, i, at, automatic.listAt)) == 0 {
			found[i] = true
		}
		if m := automatic.value.FindStringSubmatch(l); m != nil {
			v := strings.TrimSpace(strings.TrimRight(strings.TrimSpace(m[1]), ","))
			if v == "" || v == `""` || v == "''" || strings.Contains(v, ".*") || strings.Contains(v, "[a-z]") {
				found[i] = true
			}
		}
	}
	if len(platform) == 0 {
		return sortedKeys(found)
	}
	wideToo := func(i, at int) bool {
		near := append(beside(lines, skip, i, at, automatic.markAt), beside(lines, skip, i, at, automatic.listAt)...)
		return slices.ContainsFunc(near, func(j int) bool { return found[j] })
	}
	var more []int
	for i, l := range lines {
		if skip[i] {
			continue
		}
		at := onRequest.markAt(l)
		wide := at >= 0 && len(beside(lines, skip, i, at, onRequest.listAt)) == 0
		if m := onRequest.value.FindStringSubmatch(l); m != nil && !wide && admitsPlatform(m[1], platform) {
			at, wide = onRequest.listAt(l), true
		}
		if wide && !wideToo(i, at) {
			more = append(more, i)
		}
	}
	for _, i := range more {
		found[i] = true
	}
	return sortedKeys(found)
}

// unquoted gives the text of a value: what its quotes hold, or what stands before the quote that
// closes "name=value", before a comment, or before a comma at the end.
func unquoted(value string) string {
	v := strings.TrimSpace(value)
	in := strings.TrimPrefix(v, `\`)
	if in == "" || !strings.ContainsAny(in[:1], "\"'`") {
		if n := strings.IndexAny(v, "\"'`"); n >= 0 {
			return v[:n]
		}
		v, _, _ = strings.Cut(v, " #")
		return strings.TrimRight(v, ", \\")
	}
	text, _, _ := strings.Cut(in[1:], in[:1])
	return strings.TrimSuffix(text, `\`)
}

// admitsPlatform says whether the value of a list of copies on request is empty, or holds a
// pattern that admits a namespace of the platform or that cannot be read. A name is what its
// author chose, and a template or a variable is a list the guard cannot see.
func admitsPlatform(value string, platform []string) bool {
	list := unquoted(value)
	if strings.Contains(list, "{{") || strings.Contains(list, "${") || strings.HasPrefix(value, "$") {
		return false
	}
	if strings.HasPrefix(list, ">") || strings.HasPrefix(list, "|") { // the text stands on the next lines
		return true
	}
	empty := true
	for _, entry := range strings.Split(list, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		empty = false
		if plainName.MatchString(entry) {
			continue
		}
		var refused []string
		if m := refusing.FindStringSubmatch(entry); m != nil {
			refused, entry = strings.Split(m[1], "|"), m[2]
		}
		pattern, err := regexp.Compile("^(?:" + entry + ")$")
		if err != nil || slices.ContainsFunc(platform, func(n string) bool {
			return pattern.MatchString(n) && !slices.Contains(refused, n)
		}) {
			return true
		}
	}
	return empty
}

// patchKeys writes each operation of a JSON patch that sets an annotation of the reflector by
// its path as the line "<path>: <value>", so that it is judged like the annotation. A line ---
// stands between two patches, and a line of a template is kept. from gives the line of the
// file each one stands for.
func patchKeys(lines []string) (keys []string, from []int) {
	if !slices.ContainsFunc(lines, pointer.MatchString) {
		return nil, nil
	}
	var path, does, value string
	line, base := 0, -1 // base is the indent of the operations of the patch
	add := func(text string, i int) { keys, from = append(keys, text), append(from, i) }
	end := func() {
		if path != "" && does != "remove" && does != "test" {
			add(path+": "+value, line)
		}
		path, does, value = "", "", "unknown"
	}
	split := func(i int) {
		end()
		add("---", i)
	}
	end()
	skip := skipped(lines)
	for i, l := range lines {
		text := strings.TrimSpace(l)
		if text == "" || skip[i] {
			continue
		}
		if (strings.HasPrefix(text, "{{") || strings.HasPrefix(text, "%{")) && control.MatchString(text) {
			end()
			add(text, i)
			continue
		}
		if text == "---" || indent(l) < base {
			split(i)
			base = -1
		}
		plain := filled.ReplaceAllStringFunc(l, hide.Replace)
		if opens.MatchString(plain) {
			split(i)
		}
		item := strings.HasPrefix(text, "- ") || text == "-"
		if (item || strings.HasPrefix(text, "{")) && opKey.MatchString(plain) && indent(l) != base {
			split(i)
			base = indent(l)
		}
		for n, part := range strings.FieldsFunc("\x00"+plain, func(r rune) bool { return r == '{' || r == '}' }) {
			if n > 0 || item {
				end()
			}
			part = show.Replace(strings.TrimPrefix(part, "\x00"))
			if m := opName.FindStringSubmatch(part); m != nil {
				does = strings.ToLower(m[1])
			}
			if m := pointer.FindStringSubmatch(part); m != nil {
				path, line = m[1], i
			}
			if m := opValue.FindStringSubmatch(part); m != nil {
				value = `"` + unquoted(m[1]) + `"`
			}
		}
	}
	end()
	return keys, from
}

// wideReflection gives the lines of a file, counted from 1, that let the reflector copy into
// every namespace.
func wideReflection(lines []string, platform []string) []int {
	var found []int
	for _, i := range wideCopies(lines, platform) {
		found = append(found, i+1)
	}
	keys, from := patchKeys(lines)
	for _, i := range wideCopies(keys, platform) {
		found = append(found, from[i]+1)
	}
	return found
}

// legacyStoreUse gives the lines that name the legacy store, in a file that declares a user of it.
func legacyStoreUse(lines []string) []int {
	if !slices.ContainsFunc(lines, storeKind.MatchString) {
		return nil
	}
	var found []int
	for i, l := range lines {
		if legacyStore.MatchString(l) && !isComment(l) {
			found = append(found, i+1)
		}
	}
	return found
}

// ownCharts gives the folders of the charts that are not vendored.
func ownCharts(files []string) []string {
	var out []string
	for _, f := range files {
		folder, isChart := strings.CutSuffix(f, "/Chart.yaml")
		inScope := strings.HasPrefix(f, "platform/") || strings.HasPrefix(f, "products/")
		if isChart && inScope && !strings.Contains(folder+"/", "/charts/") {
			out = append(out, folder)
		}
	}
	return out
}

// isValues says whether f is a values file of the chart in folder: values.yaml, or one beside
// it that an install names (values-<name>.yaml).
func isValues(f, folder string) bool {
	name, inFolder := strings.CutPrefix(f, folder+"/")
	return inFolder && !strings.Contains(name, "/") && strings.HasPrefix(name, "values") &&
		(strings.HasSuffix(name, ".yaml") || strings.HasSuffix(name, ".yml"))
}

// platformNamespaces gives the namespaces of the kit, and two every cluster has.
func platformNamespaces(root string) ([]string, error) {
	lines, err := readLines(root, placement)
	names := []string{"default", "kube-system"}
	for _, l := range lines {
		if m := namespace.FindStringSubmatch(l); m != nil && !isComment(l) {
			names = append(names, m[1])
		}
	}
	return names, err
}

// readLines gives the lines of a text file; none for a binary file, a file that is gone, or
// one that is no regular file.
func readLines(root, file string) ([]string, error) {
	p := filepath.Join(root, filepath.FromSlash(file))
	info, err := os.Stat(p)
	if errors.Is(err, fs.ErrNotExist) || (err == nil && !info.Mode().IsRegular()) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(p) // #nosec G304 -- a file Git tracks in the tree is the input of the guard
	if err != nil || bytes.IndexByte(data, 0) >= 0 {
		return nil, err
	}
	return strings.Split(string(data), "\n"), nil
}

// scan gives the lines found in each file that holds a finding.
func scan(root string, files []string) (map[string][]int, error) {
	charts := ownCharts(files)
	platform, err := platformNamespaces(root)
	if err != nil {
		return nil, err
	}
	found := map[string][]int{}
	for _, f := range files {
		own := slices.ContainsFunc(charts, func(d string) bool { return strings.HasPrefix(f, d+"/templates/") })
		values := slices.ContainsFunc(charts, func(d string) bool { return isValues(f, d) })
		goCode := strings.HasSuffix(f, ".go") && !strings.HasSuffix(f, "_test.go")
		if !own && !values && !goCode && !strings.HasPrefix(f, "infra/") && !strings.HasPrefix(f, "clusters/") {
			continue
		}
		lines, err := readLines(root, f)
		if err != nil {
			return nil, err
		}
		judged := platform
		if goCode {
			judged = nil
		}
		hits := wideReflection(lines, judged)
		if own {
			hits = append(hits, legacyStoreUse(lines)...)
		}
		if len(hits) > 0 {
			slices.Sort(hits)
			found[f] = slices.Compact(hits)
		}
	}
	return found, nil
}

func readAllowList(root string) (map[string]int, error) {
	data, err := os.ReadFile(filepath.Join(root, allowFile)) // #nosec G304 -- the allow-list of the guard
	if err != nil {
		return nil, err
	}
	allowed := map[string]int{}
	for i, line := range strings.Split(string(data), "\n") {
		if line == "" {
			continue
		}
		m := allowLine.FindStringSubmatch(line)
		if m == nil || allowed[m[1]] > 0 {
			return nil, fmt.Errorf("%s line %d is not a new path:count line: %q", allowFile, i+1, line)
		}
		if allowed[m[1]], err = strconv.Atoi(m[2]); err != nil {
			return nil, fmt.Errorf("%s line %d: %w", allowFile, i+1, err)
		}
	}
	return allowed, nil
}

func sortedKeys[K cmp.Ordered, V any](m map[K]V) []K {
	keys := make([]K, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// check compares the findings with the allow-list and prints what differs.
func check(root string, files []string, out io.Writer) (int, error) {
	found, err := scan(root, files)
	if err != nil {
		return 2, err
	}
	allowed, err := readAllowList(root)
	if err != nil {
		return 2, err
	}
	var say []string
	total, above := 0, 0
	for _, f := range sortedKeys(found) {
		hits := found[f]
		total += len(hits)
		if len(hits) <= allowed[f] {
			continue
		}
		above++
		say = append(say, fmt.Sprintf("FAIL %s: %d finding(s), the allow-list allows %d", f, len(hits), allowed[f]))
		lines, err := readLines(root, f)
		if err != nil {
			return 2, err
		}
		for _, n := range hits {
			say = append(say, fmt.Sprintf("  %s:%d: %s", f, n, strings.TrimSpace(lines[n-1])))
		}
	}
	for _, f := range sortedKeys(allowed) {
		switch now := len(found[f]); {
		case now == 0:
			say = append(say, fmt.Sprintf("LOWER %s: delete the line '%s:%d'", allowFile, f, allowed[f]))
		case now < allowed[f]:
			say = append(say, fmt.Sprintf("LOWER %s: replace the line '%s:%d' with '%s:%d'", allowFile, f, allowed[f], f, now))
		}
	}
	code := 0
	if above > 0 {
		code = 1
		say = append(say, fmt.Sprintf("FAIL %s: %d file(s) above the allow-list %s. It may only shrink: give the mirror its list "+
			"of namespaces, or remove it; never raise or add a line.", title, above, allowFile))
	} else {
		say = append(say, fmt.Sprintf("OK %s: %d finding(s) in %d file(s), none above the allow-list.", title, total, len(found)))
	}
	_, err = fmt.Fprintln(out, strings.Join(say, "\n"))
	return code, err
}

// sel leaves the findings under path; "." is the whole tree.
func sel(found map[string][]int, path string) map[string][]int {
	path = strings.Trim(path, "/")
	out := map[string][]int{}
	for f, hits := range found {
		if path == "" || path == "." || f == path || strings.HasPrefix(f, path+"/") {
			out[f] = hits
		}
	}
	return out
}

// git runs Git in dir. A GIT_* variable of the caller (GIT_DIR, GIT_INDEX_FILE) would point it
// at another repository, so none is passed on.
func git(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...) // #nosec G204 -- the fixed calls of run below
	cmd.Dir = dir
	cmd.Env = slices.DeleteFunc(os.Environ(), func(v string) bool { return strings.HasPrefix(v, "GIT_") })
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return string(out), nil
}

func run(args []string, out io.Writer) (int, error) {
	flags := flag.NewFlagSet("reflector-scope", flag.ContinueOnError)
	root := flags.String("root", "", "the root of the repository (default: the one this runs in)")
	count := flags.String("count", "", "print the number of findings under this path")
	list := flags.String("list", "", "print path:count for each file under this path")
	if err := flags.Parse(args); err != nil {
		return 2, err
	}
	if flags.NArg() > 0 {
		return 2, fmt.Errorf("unknown arguments: %s", strings.Join(flags.Args(), " "))
	}
	if *root == "" {
		top, err := git(".", "rev-parse", "--show-toplevel")
		if err != nil {
			return 2, err
		}
		*root = strings.TrimSpace(top)
	}
	names, err := git(*root, "ls-files", "-z")
	if err != nil {
		return 2, err
	}
	files := strings.FieldsFunc(names, func(r rune) bool { return r == 0 })
	if len(files) == 0 {
		return 2, fmt.Errorf("git tracks no file under %s", *root)
	}
	if *count == "" && *list == "" {
		return check(*root, files, out)
	}
	found, err := scan(*root, files)
	if err != nil {
		return 2, err
	}
	if *count != "" {
		total := 0
		for _, hits := range sel(found, *count) {
			total += len(hits)
		}
		_, err = fmt.Fprintln(out, total)
		return 0, err
	}
	found = sel(found, *list)
	for _, f := range sortedKeys(found) {
		if _, err := fmt.Fprintf(out, "%s:%d\n", f, len(found[f])); err != nil {
			return 2, err
		}
	}
	return 0, nil
}

func main() {
	code, err := run(os.Args[1:], os.Stdout)
	if err != nil {
		fmt.Fprintln(os.Stderr, "ERROR reflector-scope:", err)
		code = max(code, 2)
	}
	os.Exit(code)
}
