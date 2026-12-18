// Command chart-suites decides which chart test suites a pull request runs:
// the matrix of .github/workflows/chart-tests-pr.yaml, printed as the GitHub
// Actions matrix JSON {"include":[{"path":"platform/<x>"},...]}, or
// {"include":[]} when no suite is selected. scripts/chart-tests-pr-matrix.sh
// calls it and keeps the interface the workflows call.
//
// The changes are `git diff --name-only <base>...<head>`: from the merge base
// to the head, the pull request's own changes. A chart (platform/<x> or
// products/<y>) is selected when
//
//  1. the pull request changes a file under <chart>/chart/, unless the only
//     changed file of the chart is <chart>/chart/Chart.yaml and its diff
//     changes nothing but lines that start `version:` or `appVersion:` (what
//     scripts/bump-chart-version.sh writes: a bump cannot change a render, and
//     the deploy-bots bump the umbrella on almost every pull request), and
//     unless <chart>/chart/tests is not a folder (no suite to run);
//  2. or a <chart>/chart/tests/*.sh names a changed file that lies outside
//     every chart folder and has two path segments at least: a chart test can
//     read a file outside its chart, a Go constant the chart must agree with
//     (SOV-270, #10835, changed no chart file and main went red). A comment
//     line (first character after blanks and tabs `#`) names nothing. A name
//     counts only whole: the byte before it is none or one outside
//     [A-Za-z0-9._-] (so "$REPO/core/x.go" names core/x.go), the byte after it
//     none or one outside [A-Za-z0-9._/-] (so core/x.go.golden does not). A
//     test names a file when one code line names its whole path, or when its
//     code lines name the file's folder (two segments at least; a `/` may
//     follow it) and the file's name: vars="$repo/tests/fixtures/variables"
//     then "$vars/today.env" names tests/fixtures/variables/today.env.
//
// The tests and the tests folders read are those of the work tree at -root,
// which is <head> in the workflow. The charts of rule 1 come in the order of
// the diff, those of rule 2 after them in byte order, each chart once. A false
// selection only runs a suite more, never one less. There is no rule on chart
// dependencies: a chart that depends on a changed chart is not selected.
//
// Usage, from tools/guards:
//
//	go run ./cmd/chart-suites -base <ref> [-head <ref>] [-root <dir>]
//
// -head defaults to HEAD, -root to the top of the Git tree of the working
// folder. Exit 0 with the matrix (possibly empty); 2 on a usage error or when
// git or a test file cannot be read (a failed diff is never an empty matrix).
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func run(args []string, out, errw io.Writer) int {
	fset := flag.NewFlagSet("chart-suites", flag.ContinueOnError)
	fset.SetOutput(errw)
	base := fset.String("base", "", "the base ref or commit (required)")
	head := fset.String("head", "HEAD", "the head ref or commit")
	root := fset.String("root", "", "the work tree whose chart tests are read (default: top of the Git tree of the working folder)")
	if err := fset.Parse(args); err != nil {
		return 2
	}
	if fset.NArg() > 0 {
		say(errw, "chart-suites: unexpected argument %q\n", fset.Arg(0))
		return 2
	}
	if *base == "" {
		say(errw, "chart-suites: -base is required\n")
		return 2
	}
	dir := *root
	if dir == "" {
		top, err := git(".", "rev-parse", "--show-toplevel")
		if err != nil {
			say(errw, "chart-suites: %v\n", err)
			return 2
		}
		dir = strings.TrimSpace(top)
	}
	charts, err := selectCharts(dir, *base, *head)
	if err != nil {
		say(errw, "chart-suites: %v\n", err)
		return 2
	}
	say(out, "%s\n", matrix(charts))
	return 0
}

func say(w io.Writer, format string, args ...any) { _, _ = fmt.Fprintf(w, format, args...) }

// chartFile is a path under the chart folder of a platform or product.
var chartFile = regexp.MustCompile(`^(platform|products)/[^/]+/chart/`)

// selectCharts is the whole decision: rule 1, then rule 2.
func selectCharts(root, base, head string) ([]string, error) {
	diff, err := git(root, "diff", "--name-only", base+"..."+head)
	if err != nil {
		return nil, err
	}
	var inCharts, outside []string
	for _, f := range strings.Split(diff, "\n") {
		switch {
		case f == "":
		case chartFile.MatchString(f):
			inCharts = append(inCharts, f)
		case strings.Contains(f, "/"):
			outside = append(outside, f)
		}
	}
	keep, err := changedCharts(root, base, head, inCharts)
	if err != nil {
		return nil, err
	}
	named, err := namedByTests(root, outside)
	if err != nil {
		return nil, err
	}
	for _, c := range named {
		if !contains(keep, c) {
			keep = append(keep, c)
		}
	}
	return keep, nil
}

// changedCharts is rule 1: the charts of the changed chart files, in the
// order of the diff, without a version bump and without a tests folder.
func changedCharts(root, base, head string, files []string) ([]string, error) {
	var charts []string
	own := map[string][]string{}
	for _, f := range files {
		c := chartOf(f)
		if _, seen := own[c]; !seen {
			charts = append(charts, c)
		}
		own[c] = append(own[c], f)
	}
	var keep []string
	for _, c := range charts {
		if len(own[c]) == 1 && own[c][0] == c+"/chart/Chart.yaml" {
			bump, err := versionOnly(root, base, head, own[c][0])
			if err != nil {
				return nil, err
			}
			if bump {
				continue
			}
		}
		if fi, err := os.Stat(filepath.Join(root, c, "chart", "tests")); err != nil || !fi.IsDir() {
			continue
		}
		keep = append(keep, c)
	}
	return keep, nil
}

// versionOnly reports whether the diff of path changes at least one line and
// only lines that start `version:` or `appVersion:`. The ---/+++ headers are
// not content, nor are the @@ hunk markers, a mode change or a rename.
func versionOnly(root, base, head, path string) (bool, error) {
	diff, err := git(root, "diff", "-U0", base+"..."+head, "--", path)
	if err != nil {
		return false, err
	}
	saw := false
	for _, l := range strings.Split(diff, "\n") {
		if strings.HasPrefix(l, "+++") || strings.HasPrefix(l, "---") {
			continue
		}
		if strings.HasPrefix(l, "+") || strings.HasPrefix(l, "-") {
			saw = true
			if c := l[1:]; !strings.HasPrefix(c, "version:") && !strings.HasPrefix(c, "appVersion:") {
				return false, nil
			}
		}
	}
	return saw, nil
}

// changed is a changed file outside the chart folders, with its folder when
// that folder has two segments at least (else dir is empty) and its name.
type changed struct{ path, dir, name string }

// namedByTests is rule 2: the charts, in byte order, one of whose
// tests/*.sh names one of the paths.
func namedByTests(root string, paths []string) ([]string, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	files := make([]changed, 0, len(paths))
	for _, p := range paths {
		i := strings.LastIndex(p, "/")
		c := changed{path: p, dir: p[:i], name: p[i+1:]}
		if !strings.Contains(c.dir, "/") {
			c.dir = ""
		}
		files = append(files, c)
	}
	fsys := os.DirFS(root)
	hit := map[string]bool{}
	for _, pattern := range []string{"platform/*/chart/tests/*.sh", "products/*/chart/tests/*.sh"} {
		tests, err := fs.Glob(fsys, pattern)
		if err != nil {
			return nil, err
		}
		for _, t := range tests {
			parts := strings.Split(t, "/")
			// A shell glob's `*` does not match a name that starts with a dot.
			if strings.HasPrefix(parts[1], ".") || strings.HasPrefix(parts[4], ".") {
				continue
			}
			if hit[chartOf(t)] {
				continue
			}
			full := filepath.Join(root, filepath.FromSlash(t))
			if fi, err := os.Stat(full); err == nil && fi.IsDir() {
				continue
			}
			text, err := os.ReadFile(full) // #nosec G304 -- a chart test of the tree the caller names
			if err != nil {
				return nil, err
			}
			if names(string(text), files) {
				hit[chartOf(t)] = true
			}
		}
	}
	charts := make([]string, 0, len(hit))
	for c := range hit {
		charts = append(charts, c)
	}
	sort.Strings(charts)
	return charts, nil
}

// names reports whether the code lines of one test name one of the files.
func names(text string, files []changed) bool {
	seenDir := make([]bool, len(files))
	seenName := make([]bool, len(files))
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(strings.TrimLeft(line, " \t"), "#") {
			continue
		}
		for i, f := range files {
			if whole(line, f.path, false) {
				return true
			}
			if f.dir == "" {
				continue
			}
			if whole(line, f.dir, true) {
				seenDir[i] = true
			}
			if whole(line, f.name, false) {
				seenName[i] = true
			}
			if seenDir[i] && seenName[i] {
				return true
			}
		}
	}
	return false
}

// whole reports whether t stands whole somewhere in line: no name byte
// ([A-Za-z0-9._-]) before it, and after it no name byte and no `/` unless
// slashAfter.
func whole(line, t string, slashAfter bool) bool {
	if t == "" {
		return false
	}
	for off := 0; off < len(line); {
		k := strings.Index(line[off:], t)
		if k < 0 {
			return false
		}
		at := off + k
		end := at + len(t)
		before := at == 0 || !nameByte(line[at-1])
		after := end == len(line) || !nameByte(line[end]) && (line[end] != '/' || slashAfter)
		if before && after {
			return true
		}
		off = at + 1
	}
	return false
}

func nameByte(b byte) bool {
	return 'A' <= b && b <= 'Z' || 'a' <= b && b <= 'z' || '0' <= b && b <= '9' || b == '.' || b == '_' || b == '-'
}

// chartOf is the chart of a path under platform/ or products/: its first two
// segments.
func chartOf(path string) string {
	parts := strings.SplitN(path, "/", 3)
	if len(parts) < 2 {
		return path
	}
	return parts[0] + "/" + parts[1]
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// matrix is the GitHub Actions matrix JSON of the charts, as `jq -c` writes it.
func matrix(charts []string) string {
	type entry struct {
		Path string `json:"path"`
	}
	include := make([]entry, 0, len(charts))
	for _, c := range charts {
		include = append(include, entry{c})
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(struct {
		Include []entry `json:"include"`
	}{include})
	return strings.TrimSuffix(buf.String(), "\n")
}

func git(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...) // #nosec G204 -- git with the command's own arguments and the refs and root the caller names
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return string(out), nil
}
