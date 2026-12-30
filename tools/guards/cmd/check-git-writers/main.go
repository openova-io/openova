// Command check-git-writers is guard G3 of the control plane (work package CTL-250,
// ADR-0021 decision C4): Git is written through one commit library, gitwrite, on the
// Gitea client. Every other writer of Git may only become fewer.
//
// It counts three metrics, per file:
//
//	gitea_calls         every file of the repository whose name ends in .go and not in
//	                    _test.go, outside core/controllers/pkg/gitea/ (the client) and
//	                    core/controllers/pkg/gitwrite/ (the commit library): the matches of
//	                      \.\s*(PutFile|PutFileIfMatch|DeleteFile|CommitFiles[A-Za-z0-9_]*|CreatePullRequest)\s*\(
//	                    a Gitea write call; the call may break after the dot.
//	git_exec            the same files outside tools/ (the repository's tooling, which runs
//	                    git on its own checkout): the matches of
//	                      exec\.Command\(\s*"git"\s*[,)]  and
//	                      exec\.CommandContext\(\s*[^,]*,\s*"git"\s*[,)]
//	                    a Go program that runs git.
//	git_push_templates  every file under the templates/ folder of a chart (a folder that
//	                    holds Chart.yaml): 1 when a line matches
//	                      \bgit(\s+-[cC]\s+([^\s"]*"[^"]*"[^\s"]*|\S+))*\s+push\b
//	                    (git push, also after options -c or -C, whose value may be quoted)
//	                    after the Helm comments {{/* ... */}} are dropped and outside a line
//	                    whose first characters other than blanks are #.
//
// In Go files, lines whose first characters other than blanks are // are dropped first.
// Folders named .git or node_modules are not read.
//
// The counts are compared with scripts/baselines/git-writers.json, the baseline format
// of the guards (as scripts/baselines/access.json):
//
//	{"schema": "openova.io/guard-baseline/v1",
//	 "counts": {"gitea_calls": {"<path>": <n>}, "git_exec": {...}, "git_push_templates": {...}},
//	 "allow": [{"metric": "git_exec", "path": "<path>", "count": 1,
//	            "reason": "<ten characters or more>", "owner": "<area prefix>"}]}
//
// A path absent from a metric is allowed zero, and every entry is a whole number of 1 or
// more: a file at zero leaves the baseline. An allow entry covers matches that are
// permanent or belong to another area; its count is subtracted from the file's count
// first. Rules, each shown to fail by main_test.go:
//
//	a file's count is above its entry         FAIL (a new Git writer)
//	an entry is above the file's count        a line with the room; cmd/ratchet-slack keeps it short
//	an allow entry is above the file's count  FAIL (lower the allow entry in the same change)
//	the baseline or an allow entry is malformed, or the tree holds no commit library,
//	no non-test Go file or no chart           FAIL (nothing can be judged)
//
// Every run that can read the tree prints, as its last three lines, <metric>=<total> for
// gitea_calls, git_exec and git_push_templates: the matches the allow list does not cover.
//
// Usage (from tools/guards): go run ./cmd/check-git-writers [-root <repository root>]
// Exit 0 when the rules hold, 1 on a finding or when the tree or the baseline cannot be
// read, 2 on wrong usage.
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
	"sort"
	"strings"
	"unicode"
)

const (
	// Baseline is the repository path of the baseline file.
	Baseline = "scripts/baselines/git-writers.json"
	// Schema is the schema the baseline carries.
	Schema = "openova.io/guard-baseline/v1"
	// Library is the commit library; a tree without it cannot be judged.
	Library = "core/controllers/pkg/gitwrite"
	// Client is the Gitea client the commit library is built on.
	Client = "core/controllers/pkg/gitea"
	// Tooling is the folder of the repository's tooling, not read by git_exec.
	Tooling = "tools"

	GiteaCalls       = "gitea_calls"
	GitExec          = "git_exec"
	GitPushTemplates = "git_push_templates"

	me = "check-git-writers: FAIL, "
)

// Metrics are the metrics in the order their totals are printed.
var Metrics = []string{GiteaCalls, GitExec, GitPushTemplates}

var (
	giteaWrite  = regexp.MustCompile(`\.\s*(PutFile|PutFileIfMatch|DeleteFile|CommitFiles[A-Za-z0-9_]*|CreatePullRequest)\s*\(`)
	gitExec     = regexp.MustCompile(`exec\.Command\(\s*"git"\s*[,)]|exec\.CommandContext\(\s*[^,]*,\s*"git"\s*[,)]`)
	gitPush     = regexp.MustCompile(`\bgit(\s+-[cC]\s+([^\s"]*"[^"]*"[^\s"]*|\S+))*\s+push\b`)
	helmComment = regexp.MustCompile(`(?s)\{\{-?\s*/\*.*?\*/\s*-?\}\}`)
	owner       = regexp.MustCompile(`^[A-Z]{3}$`)
)

// Found is, per metric, per repository path, the line numbers of the matches.
type Found map[string]map[string][]int

// within reports whether p is the folder dir or lies under it.
func within(p, dir string) bool { return p == dir || strings.HasPrefix(p, dir+"/") }

// blankLines replaces every line of text whose first characters other than blanks
// start with prefix by an empty line, so the line numbers stay.
func blankLines(text, prefix string) string {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		if strings.HasPrefix(strings.TrimLeftFunc(line, unicode.IsSpace), prefix) {
			lines[i] = ""
		}
	}
	return strings.Join(lines, "\n")
}

// lineNumbers returns the line (1-based) on which each match of re in text starts.
func lineNumbers(re *regexp.Regexp, text string) []int {
	var out []int
	for _, m := range re.FindAllStringIndex(text, -1) {
		out = append(out, strings.Count(text[:m[0]], "\n")+1)
	}
	return out
}

// pushLine is the first line of a chart template that runs git push, or 0.
func pushLine(text string) int {
	text = helmComment.ReplaceAllStringFunc(text, func(c string) string { return strings.Repeat("\n", strings.Count(c, "\n")) })
	for i, line := range strings.Split(blankLines(text, "#"), "\n") {
		if gitPush.MatchString(line) {
			return i + 1
		}
	}
	return 0
}

// Measure reads the tree and returns the matches of every metric.
func Measure(tree fs.FS) (Found, error) {
	if info, err := fs.Stat(tree, Library); err != nil || !info.IsDir() {
		return nil, fmt.Errorf("%s is not a directory; nothing can be judged", Library)
	}
	var goFiles, charts []string
	err := fs.WalkDir(tree, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if p != "." && (d.Name() == ".git" || d.Name() == "node_modules") {
				return fs.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		switch name := d.Name(); {
		case strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, "_test.go"):
			goFiles = append(goFiles, p)
		case name == "Chart.yaml":
			charts = append(charts, path.Dir(p))
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("the tree cannot be read: %v", err)
	}
	if len(goFiles) == 0 || len(charts) == 0 {
		return nil, fmt.Errorf("the tree holds %d non-test Go files and %d charts; nothing can be judged", len(goFiles), len(charts))
	}
	found := Found{GiteaCalls: {}, GitExec: {}, GitPushTemplates: {}}
	for _, p := range goFiles {
		b, err := fs.ReadFile(tree, p)
		if err != nil {
			return nil, fmt.Errorf("%s cannot be read: %v", p, err)
		}
		text := blankLines(string(b), "//")
		if !within(p, Client) && !within(p, Library) {
			if at := lineNumbers(giteaWrite, text); len(at) > 0 {
				found[GiteaCalls][p] = at
			}
		}
		if !within(p, Tooling) {
			if at := lineNumbers(gitExec, text); len(at) > 0 {
				found[GitExec][p] = at
			}
		}
	}
	for _, chart := range charts {
		templates := path.Join(chart, "templates")
		if info, err := fs.Stat(tree, templates); err != nil || !info.IsDir() {
			continue
		}
		err := fs.WalkDir(tree, templates, func(p string, d fs.DirEntry, err error) error {
			if err != nil || !d.Type().IsRegular() {
				return err
			}
			b, err := fs.ReadFile(tree, p)
			if err != nil {
				return err
			}
			if at := pushLine(string(b)); at > 0 {
				found[GitPushTemplates][p] = []int{at}
			}
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("%s cannot be read: %v", templates, err)
		}
	}
	return found, nil
}

// Allow is one entry of the allow list.
type Allow struct {
	Metric, Path, Reason, Owner string
	Count                       int
}

// Read reads the baseline of the tree: the counts it allows per metric and path, and
// the allow list.
func Read(tree fs.FS) (map[string]map[string]int, []Allow, error) {
	b, err := fs.ReadFile(tree, Baseline)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, errors.New("is missing")
	}
	if err != nil {
		return nil, nil, fmt.Errorf("cannot be read: %v", err)
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var doc any
	if err := dec.Decode(&doc); err != nil {
		return nil, nil, fmt.Errorf("cannot be read: %v", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, nil, errors.New("cannot be read: text after the JSON value")
	}
	top, ok := doc.(map[string]any)
	if !ok || strings.Join(keys(top), " ") != "allow counts schema" {
		return nil, nil, errors.New("must hold exactly the keys allow, counts and schema")
	}
	if s, ok := top["schema"].(string); !ok || s != Schema {
		got, _ := json.Marshal(top["schema"])
		return nil, nil, fmt.Errorf("has the schema %s, not %s", got, Schema)
	}
	counts, ok := top["counts"].(map[string]any)
	sorted := append([]string(nil), Metrics...)
	sort.Strings(sorted)
	if !ok || strings.Join(keys(counts), " ") != strings.Join(sorted, " ") {
		return nil, nil, errors.New("must hold counts for exactly the metrics " + strings.Join(Metrics, ", "))
	}
	allowed := map[string]map[string]int{}
	for _, metric := range Metrics {
		entries, ok := counts[metric].(map[string]any)
		if !ok {
			return nil, nil, fmt.Errorf("must map each path to a number under %s", metric)
		}
		allowed[metric] = map[string]int{}
		for _, p := range keys(entries) {
			n, ok := wholeNumber(entries[p])
			if !ok || n < 1 {
				got, _ := json.Marshal(entries[p])
				return nil, nil, fmt.Errorf("allows %s for %s under %s; every entry is a whole number of 1 or more, and a file at zero leaves the baseline", got, p, metric)
			}
			allowed[metric][p] = n
		}
	}
	list, ok := top["allow"].([]any)
	if !ok {
		return nil, nil, errors.New("has an allow that is not a list")
	}
	var allow []Allow
	seen := map[string]bool{}
	for i, raw := range list {
		a, err := allowEntry(raw)
		if err != nil {
			return nil, nil, fmt.Errorf("allow[%d]: %v", i, err)
		}
		if seen[a.Metric+" "+a.Path] {
			return nil, nil, fmt.Errorf("allow[%d]: a second entry for %s %s; one entry per metric and path", i, a.Metric, a.Path)
		}
		seen[a.Metric+" "+a.Path] = true
		allow = append(allow, a)
	}
	return allowed, allow, nil
}

// allowEntry checks one entry of the allow list.
func allowEntry(raw any) (Allow, error) {
	m, ok := raw.(map[string]any)
	if !ok || strings.Join(keys(m), " ") != "count metric owner path reason" {
		return Allow{}, errors.New("an entry has exactly the keys count, metric, owner, path and reason")
	}
	var a Allow
	a.Metric, _ = m["metric"].(string)
	a.Path, _ = m["path"].(string)
	a.Reason, _ = m["reason"].(string)
	a.Owner, _ = m["owner"].(string)
	n, ok := wholeNumber(m["count"])
	switch {
	case !contains(Metrics, a.Metric):
		return Allow{}, fmt.Errorf("metric must be one of %s", strings.Join(Metrics, ", "))
	case a.Path == "":
		return Allow{}, errors.New("path must be a repository path")
	case !ok || n < 1:
		return Allow{}, errors.New("count must be a whole number of 1 or more")
	case len(strings.TrimSpace(a.Reason)) < 10:
		return Allow{}, errors.New("reason must be ten characters or more")
	case !owner.MatchString(a.Owner):
		return Allow{}, errors.New("owner must be an area prefix of three capital letters")
	}
	a.Count = n
	return a, nil
}

// wholeNumber accepts a JSON integer literal only: not 1.0, not 1e0, not "1", not true.
func wholeNumber(v any) (int, bool) {
	num, ok := v.(json.Number)
	if !ok || strings.ContainsAny(string(num), ".eE") {
		return 0, false
	}
	n, err := num.Int64()
	if err != nil || n > 1<<31 {
		return 0, false
	}
	return int(n), true
}

func keys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// Check judges the tree at root: the findings, a line for each entry above its count, the
// total of each metric after the allow list, and an error when the tree cannot be read (no totals then). A baseline that
// cannot be read is one finding, and the totals are then the counts before the allow list.
func Check(root string) (findings, slack []string, totals map[string]int, err error) {
	tree := os.DirFS(root)
	found, err := Measure(tree)
	if err != nil {
		return nil, nil, nil, err
	}
	have := map[string]map[string]int{}
	totals = map[string]int{}
	for _, metric := range Metrics {
		have[metric] = map[string]int{}
		for p, at := range found[metric] {
			have[metric][p] = len(at)
			totals[metric] += len(at)
		}
	}
	allowed, allow, err := Read(tree)
	if err != nil {
		return []string{Baseline + " " + err.Error()}, nil, totals, nil
	}
	for _, a := range allow {
		now := have[a.Metric][a.Path]
		if a.Count > now {
			findings = append(findings, fmt.Sprintf("%s: %s has %d, its allow entry says %d; lower the allow entry in the same change", a.Metric, a.Path, now, a.Count))
		}
		net := max(now-a.Count, 0)
		totals[a.Metric] -= now - net
		have[a.Metric][a.Path] = net
	}
	for _, metric := range Metrics {
		union := map[string]bool{}
		for p, n := range have[metric] {
			if n > 0 {
				union[p] = true
			}
		}
		for p := range allowed[metric] {
			union[p] = true
		}
		for _, p := range keys(union) {
			h, a := have[metric][p], allowed[metric][p]
			switch {
			case h > a:
				at := make([]string, 0, len(found[metric][p]))
				for _, n := range found[metric][p] {
					at = append(at, fmt.Sprint(n))
				}
				findings = append(findings, fmt.Sprintf("%s: %s has %d, the baseline allows %d (lines %s); a new Git writer is not allowed, commit through %s", metric, p, h, a, strings.Join(at, ", "), Library))
			case h < a:
				slack = append(slack, fmt.Sprintf("slack %s: %s: %s: at %d, baseline %d, room %d", Baseline, metric, p, h, a, a-h))
			}
		}
	}
	return findings, slack, totals, nil
}

func repositoryRoot() (string, error) {
	out, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return "", fmt.Errorf("find the repository root with git: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}

func run(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("check-git-writers", flag.ContinueOnError)
	flags.SetOutput(stderr)
	root := flags.String("root", "", "repository root (default: the root Git reports)")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if flags.NArg() > 0 {
		say(stderr, "usage: check-git-writers [-root <repository root>]\n")
		return 2
	}
	if *root == "" {
		r, err := repositoryRoot()
		if err != nil {
			say(stdout, "%s%v\n", me, err)
			return 1
		}
		*root = r
	}
	findings, slack, totals, err := Check(*root)
	if err != nil {
		say(stdout, "%s%v\n", me, err)
		return 1
	}
	for _, f := range findings {
		say(stdout, "%s%s\n", me, f)
	}
	for _, s := range slack {
		say(stdout, "check-git-writers: %s\n", s)
	}
	for _, metric := range Metrics {
		say(stdout, "%s=%d\n", metric, totals[metric])
	}
	if len(findings) > 0 {
		return 1
	}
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
