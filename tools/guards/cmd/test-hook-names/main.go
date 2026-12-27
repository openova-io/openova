// Command test-hook-names: within one chart no two hook objects of Helm's test
// phase share a name.
//
// Flux records the outcome of a release's test hooks by the hook's name alone
// (status.history[0].testHooks of the HelmRelease), not by its kind. When the
// function test Job and, say, its network policy carry one name, the policy's
// outcome lands in the Job's entry: the policy is applied at once and counts as
// passed, so the release reads "Succeeded" while the Job is still failing.
//
//	metadata:
//	  name: {{ .Release.Name }}-function-test           the Job
//	  name: {{ .Release.Name }}-function-test-egress    its network policy
//
// The guard reads the templates Git lists (tracked, and new files Git does not
// ignore) in every folder templates/, takes the documents whose annotation
// helm.sh/hook names the test phase, and compares their metadata.name across
// all files of the chart. A variable of the file is replaced by what it was set
// to, and a printf of %s by its result, so two spellings of one name are one
// name. There is no exception list.
//
// It fails (exit 1) on
//
//	shared    two test hook objects of one chart with the same name;
//	unnamed   a test hook object whose name the guard cannot find.
//
// Not seen: a hook annotation that comes out of an include, a name that an
// include makes, compared with the same name written out, and one document that
// a range renders more than once.
//
// Usage, from tools/guards:
//
//	go run ./cmd/test-hook-names    exit 1 on a finding, 2 when it cannot read or finds no test hook
package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"regexp"
	"strings"
)

const name = "test-hook-names"

const remedy = "Give each hook object of the test a name of its own (the Job <release>-function-test, its helpers <release>-function-test-account, -role, -rolebinding, -egress or -ingress): Flux records the outcome of a test hook by its name alone."

var (
	templateFile = regexp.MustCompile(`^(.*?)/templates/.*\.(?:ya?ml|tpl)$`)
	comment      = regexp.MustCompile(`(?s)\{\{-?\s*/\*.*?\*/\s*-?\}\}`)
	separator    = regexp.MustCompile(`^---(\s|$)`)
	hookLine     = regexp.MustCompile(`^\s*["']?helm\.sh/hook["']?\s*:\s*([^#]*)`)
	testPhase    = regexp.MustCompile(`(?:^|[\s,"'])test(?:-success)?(?:$|[\s,"'])`)
	kindLine     = regexp.MustCompile(`^kind:\s*["']?([^\s"'#]+)`)
	topKey       = regexp.MustCompile(`^[A-Za-z]`)
	nameLine     = regexp.MustCompile(`^  ["']?name["']?:\s*(.*?)\s*$`)
	assignment   = regexp.MustCompile(`\{\{-?\s*(\$\w+)\s*:=\s*(.*?)\s*-?\}\}`)
	action       = regexp.MustCompile(`\{\{-?\s*(.*?)\s*-?\}\}`)
	printfOf     = regexp.MustCompile(`^\(?printf\s+"([^"]*)"((?:\s+(?:"[^"]*"|[.$][\w.]*))*)\)?((?:\s*\|.*)?)$`)
	argument     = regexp.MustCompile(`"[^"]*"|[.$][\w.]*`)
)

// A hook is one object of the test phase as its template states it.
type hook struct {
	File string
	Line int // of the name, or of the hook annotation when there is no name
	Kind string
	Name string // resolved; empty when the document states none
}

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func run(args []string, out, errw io.Writer) int {
	flags := flag.NewFlagSet(name, flag.ContinueOnError)
	flags.SetOutput(errw)
	root := flags.String("root", "", "the repository root (default: the top of the Git tree of the working folder)")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *root == "" {
		top, err := git(".", "rev-parse", "--show-toplevel")
		if err != nil {
			say(errw, "%s: cannot find the repository root: %v\n", name, err)
			return 2
		}
		*root = strings.TrimSpace(top)
	}
	listed, err := git(*root, "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	if err != nil {
		say(errw, "%s: cannot list the files: %v\n", name, err)
		return 2
	}
	tree := os.DirFS(*root)
	var charts []string // in the order Git lists them
	hooks := map[string][]hook{}
	total := 0
	for _, p := range strings.Split(listed, "\x00") {
		m := templateFile.FindStringSubmatch(p)
		if m == nil {
			continue
		}
		info, err := fs.Stat(tree, p)
		if errors.Is(err, fs.ErrNotExist) || (err == nil && !info.Mode().IsRegular()) {
			continue // deleted in the working tree, or a link to a folder
		}
		if err != nil {
			say(errw, "%s: %v\n", name, err)
			return 2
		}
		b, err := fs.ReadFile(tree, p)
		if err != nil {
			say(errw, "%s: %v\n", name, err)
			return 2
		}
		found := scan(p, string(b))
		if len(found) == 0 {
			continue
		}
		if hooks[m[1]] == nil {
			charts = append(charts, m[1])
		}
		hooks[m[1]] = append(hooks[m[1]], found...)
		total += len(found)
	}
	if total == 0 {
		say(errw, "%s: no test hook was found in any chart: nothing was measured\n", name)
		return 2
	}
	bad := 0
	for _, c := range charts {
		for _, f := range judge(hooks[c]) {
			bad++
			say(out, "FAIL %s\n", f)
		}
	}
	if bad > 0 {
		say(out, "%s: %d findings in %d test hook objects of %d charts. %s\n", name, bad, total, len(charts), remedy)
		return 1
	}
	say(out, "%s: OK, %d test hook objects of %d charts, each with a name of its own within its chart\n", name, total, len(charts))
	return 0
}

// judge compares the test hook objects of one chart.
func judge(hooks []hook) []string {
	var out []string
	first := map[string]hook{}
	for _, h := range hooks {
		if h.Name == "" {
			out = append(out, fmt.Sprintf("unnamed %s:%d: a %s of the test phase without a metadata.name the guard can read", h.File, h.Line, h.Kind))
			continue
		}
		if f, ok := first[h.Name]; ok {
			out = append(out, fmt.Sprintf("shared %s:%d: %s %q has the name of the %s at %s:%d", h.File, h.Line, h.Kind, h.Name, f.Kind, f.File, f.Line))
			continue
		}
		first[h.Name] = h
	}
	return out
}

// scan finds the test hook objects of one template file.
func scan(file, text string) []hook {
	// Comments go, their line breaks stay, so that the line numbers hold.
	text = comment.ReplaceAllStringFunc(text, func(c string) string { return strings.Repeat("\n", strings.Count(c, "\n")) })
	vars := map[string]string{}
	for _, m := range assignment.FindAllStringSubmatch(text, -1) {
		vars[m[1]] = m[2]
	}
	var out []hook
	h, isTest, inMeta := hook{File: file, Kind: "object"}, false, false
	flush := func() {
		if isTest {
			out = append(out, h)
		}
		h, isTest, inMeta = hook{File: file, Kind: "object"}, false, false
	}
	for i, l := range strings.Split(text, "\n") {
		if separator.MatchString(l) {
			flush()
			continue
		}
		if topKey.MatchString(l) {
			inMeta = strings.HasPrefix(l, "metadata:")
		}
		if m := kindLine.FindStringSubmatch(l); m != nil {
			h.Kind = m[1]
		}
		if m := nameLine.FindStringSubmatch(l); m != nil && inMeta && h.Name == "" {
			h.Name, h.Line = resolve(m[1], vars), i+1
		}
		if m := hookLine.FindStringSubmatch(l); m != nil && testPhase.MatchString(m[1]) {
			isTest = true
			if h.Line == 0 {
				h.Line = i + 1
			}
		}
	}
	flush()
	return out
}

// resolve writes a name in one form: without quotes, a variable replaced by its
// value, a printf of %s by its result, one space inside the braces. What cuts a
// long name (trunc, trimSuffix) is left out. It repeats while a value names
// another variable, a few times at most, so a variable set from itself ends.
func resolve(value string, vars map[string]string) string {
	value = strings.Trim(value, `"'`)
	for i := 0; i < 5; i++ {
		next := action.ReplaceAllStringFunc(value, func(a string) string {
			expr := action.FindStringSubmatch(a)[1]
			if v, ok := vars[expr]; ok {
				expr = v
			}
			if m := printfOf.FindStringSubmatch(expr); m != nil {
				args := argument.FindAllString(m[2], -1)
				if len(args) == strings.Count(m[1], "%s") && strings.Count(m[1], "%") == len(args) {
					s := m[1]
					for _, arg := range args {
						if strings.HasPrefix(arg, `"`) {
							arg = strings.Trim(arg, `"`)
						} else {
							arg = "{{ " + arg + " }}"
						}
						s = strings.Replace(s, "%s", arg, 1)
					}
					return s
				}
			}
			return "{{ " + expr + " }}"
		})
		if next == value {
			break
		}
		value = next
	}
	return value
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
