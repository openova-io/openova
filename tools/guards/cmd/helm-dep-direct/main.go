// Command helm-dep-direct holds that no script, tool or workflow of the checks builds the
// dependencies of a chart with helm itself: every `helm dependency build`,
// `helm dependency update` and `--dependency-update` under scripts/, tools/ and
// .github/workflows/, and in each chart test (platform/<x>/chart/tests/<y>.sh,
// products/<x>/chart/tests/<y>.sh) that a workflow runs by its path, goes through
// scripts/helm-dep.sh, which retries a download that failed.
//
// Why: the checks of one pull request download hundreds of chart archives and indexes,
// many of them release files on github.com, and from the CI runners those downloads fail
// in bursts (helm: "failed to fetch <url> : 618", measured 30 November 2026 on five pull
// requests that touched no chart). One failed download failed the check; a re-run passed.
//
// A direct run is a code line (not a comment and no message: echo, printf, fail, a step
// name, t.Fatalf, fmt., …) that runs helm dependency (or dep) build, update (or up) in a
// shell (`helm dependency build x`, `"$helm" dep up`, `(cd x && helm dependency build)`,
// `timeout 90 helm dependency build x`, `run: helm dependency build x`) or holds it as an
// argument list after a helm word (exec.Command(helmBin, "dependency", "build", dir),
// ["helm", "dependency", "update", chart]), or passes helm `--dependency-update` (helm
// template, install, upgrade or package then updates the dependencies itself, without a
// retry). Markdown is not read, nor the folders of this command and of umbrella-deps:
// their tests are fixtures of these patterns. A chart test is read when a code line of a
// workflow names its path; the chart tests that chart-tests-pr.yaml and the release run
// through a glob run after the step that builds the chart's dependencies.
//
// allowed.txt names each file that may still run helm directly, the number of its direct
// runs and the reason (a site that cannot go through the script). Rules, each shown to
// fail by main_test.go:
//
//	D1  a file runs helm dependency build or update directly more often than allowed.txt
//	    allows it (a file it does not name is allowed none);
//	D2  allowed.txt allows a file more runs than the file has (lower the number, remove
//	    the line at zero), or names a file that does not exist: the list only shrinks;
//	D3  scripts/helm-dep.sh, which every moved site runs, is a file and executable.
//
// What it cannot see: the short flag `helm package -u`, a helm that a program reaches
// through a name without "helm" in it, a command assembled from parts, a chart test that
// a workflow runs through a glob or that a script (not a workflow) runs, and the folders
// tests/ and platform/ or products/ outside those chart tests.
//
// Usage (from tools/guards): go run ./cmd/helm-dep-direct [--root <repository root>]
// [--allowed <file>]. Exit 0 when every rule holds, 1 when one does not, 2 when the tree
// or the allow-list cannot be read.
package main

import (
	"bufio"
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

const (
	// Script is the one entry point every dependency build goes through.
	Script = "scripts/helm-dep.sh"
	// AllowedFile is the allow-list, relative to the repository root.
	AllowedFile = "tools/guards/cmd/helm-dep-direct/allowed.txt"
	selfDir     = "tools/guards/cmd/helm-dep-direct"
	umbrellaDir = "tools/guards/cmd/umbrella-deps"
)

// Roots are the folders judged: the scripts, the tools and the workflows of the checks.
var Roots = []string{"scripts", "tools", ".github/workflows"}

// workflows is the root whose code lines name the chart tests that are judged too.
const workflows = ".github/workflows"

const helmWord = `(?:"?\$\{?[A-Za-z_]*(?:helm|HELM)[A-Za-z_]*\}?"?|helm)`

var (
	shellRun      = regexp.MustCompile(`(?:^|[\s;&|({=!])` + helmWord + `\s+(?:[^\s|;&]+\s+)*?(?:dependency|dep)\s+(?:build|update|up)(?:[\s");&|]|$)`)
	inlineMessage = regexp.MustCompile(`[\s;&|({](?:echo|printf|log|say|die|fail|warn)\s`)
	argRun        = regexp.MustCompile(`(?:\bhelm\w*|\bHELM\w*|["']helm["']\)?)\s*,\s*["'](?:dependency|dep)["']\s*,\s*["'](?:build|update|up)["']`)
	depUpdate     = regexp.MustCompile(`(?:^|[\s"'` + "`" + `])--dependency-update(?:[\s"'` + "`" + `=,)\]]|$)`)
	chartTest     = regexp.MustCompile(`\b(?:platform|products)/[A-Za-z0-9_.-]+/chart/tests/[A-Za-z0-9_.-]+\.sh\b`)
	messages      = []string{"#", "//", "/*", "*", "echo ", "printf ", "log ", "say ", "die ", "fail ", "warn ", "bad ", "ok ",
		"::", "- name:", "name:", "description:", "t.Fatal", "t.Error", "t.Log", "t.Skip", "fmt.", "return fmt.", "print(", "raise "}
)

// Allowance is one line of allowed.txt.
type Allowance struct {
	Runs   int
	Reason string
}

// Finding is one broken rule.
type Finding struct {
	Rule string
	Path string
	Why  string
}

func (f Finding) String() string {
	return fmt.Sprintf("helm-dep-direct: FAIL %s %s: %s", f.Rule, f.Path, f.Why)
}

// code reports whether a line is code: not a comment and no message.
func code(line string) bool {
	t := strings.TrimSpace(line)
	if t == "" {
		return false
	}
	for _, p := range messages {
		if strings.HasPrefix(t, p) {
			return false
		}
	}
	return true
}

// Direct reports whether a line runs helm dependency build or update itself. A message
// later on the line (`… || { echo "helm dependency build failed"; exit 2; }`) is not read.
func Direct(line string) bool {
	if loc := inlineMessage.FindStringIndex(line); loc != nil {
		line = line[:loc[0]]
	}
	return code(line) && (shellRun.MatchString(line) || argRun.MatchString(line) || depUpdate.MatchString(line))
}

// scanFile adds the direct runs of one file to runs, and the chart tests that its code
// lines name to tests when it is a workflow.
func scanFile(fsys fs.FS, p string, runs map[string][]int, tests map[string]bool) error {
	b, err := fs.ReadFile(fsys, p)
	if err != nil {
		return err
	}
	if bytes.IndexByte(b, 0) >= 0 {
		return nil
	}
	workflow := strings.HasPrefix(p, workflows+"/")
	for i, l := range strings.Split(string(b), "\n") {
		if Direct(l) {
			runs[p] = append(runs[p], i+1)
		}
		if workflow && code(l) {
			for _, t := range chartTest.FindAllString(l, -1) {
				tests[t] = true
			}
		}
	}
	return nil
}

// Scan returns, for each file under Roots and each chart test a workflow runs by its
// path that runs helm dependency build or update directly, the 1-based numbers of those
// lines.
func Scan(root string) (map[string][]int, error) {
	fsys := os.DirFS(root)
	runs := map[string][]int{}
	tests := map[string]bool{}
	for _, r := range Roots {
		if _, err := fs.Stat(fsys, r); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		err := fs.WalkDir(fsys, r, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				switch {
				case p == selfDir, p == umbrellaDir, d.Name() == ".git", d.Name() == "node_modules", d.Name() == "vendor":
					return fs.SkipDir
				}
				return nil
			}
			if !d.Type().IsRegular() || path.Ext(p) == ".md" {
				return nil
			}
			return scanFile(fsys, p, runs, tests)
		})
		if err != nil {
			return nil, err
		}
	}
	names := make([]string, 0, len(tests))
	for t := range tests {
		names = append(names, t)
	}
	sort.Strings(names)
	for _, t := range names {
		if st, err := fs.Stat(fsys, t); err != nil || !st.Mode().IsRegular() {
			continue // a path a workflow names that is no file of the tree runs nothing
		}
		if err := scanFile(fsys, t, runs, tests); err != nil {
			return nil, err
		}
	}
	return runs, nil
}

// Check applies D1, D2 and D3 to the tree at root.
func Check(root string, allowed map[string]Allowance) (map[string][]int, []Finding, error) {
	runs, err := Scan(root)
	if err != nil {
		return nil, nil, err
	}
	var findings []Finding
	files := make([]string, 0, len(runs)+len(allowed))
	for p := range runs {
		files = append(files, p)
	}
	for p := range allowed {
		if _, ok := runs[p]; !ok {
			files = append(files, p)
		}
	}
	sort.Strings(files)
	for _, p := range files {
		have, a := len(runs[p]), allowed[p]
		switch {
		case have > a.Runs:
			findings = append(findings, Finding{"D1", p, fmt.Sprintf("runs helm dependency build or update directly on line(s) %s, %d allowed: run %s <build|update> <chart dir> instead, which retries a failed download", lines(runs[p]), a.Runs, Script)})
		case have < a.Runs:
			if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(p))); err != nil {
				findings = append(findings, Finding{"D2", p, fmt.Sprintf("%s names a file that does not exist: remove its line", AllowedFile)})
				continue
			}
			findings = append(findings, Finding{"D2", p, fmt.Sprintf("%s allows %d direct run(s), the file has %d: lower the number (remove the line at zero)", AllowedFile, a.Runs, have)})
		}
	}
	st, err := os.Stat(filepath.Join(root, filepath.FromSlash(Script)))
	if err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0o111 == 0 {
		findings = append(findings, Finding{"D3", Script, "is not an executable file: every moved site runs it"})
	}
	return runs, findings, nil
}

func lines(ns []int) string {
	s := make([]string, len(ns))
	for i, n := range ns {
		s[i] = strconv.Itoa(n)
	}
	return strings.Join(s, ",")
}

// ParseAllowed reads allowed.txt: one `<path> <runs> <reason>` a line, # for comments.
func ParseAllowed(r io.Reader) (map[string]Allowance, error) {
	allowed := map[string]Allowance{}
	sc := bufio.NewScanner(r)
	n := 0
	for sc.Scan() {
		n++
		t := strings.TrimSpace(sc.Text())
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		f := strings.Fields(t)
		if len(f) < 3 {
			return nil, fmt.Errorf("line %d: want <path> <runs> <reason>, got %q", n, t)
		}
		runs, err := strconv.Atoi(f[1])
		if err != nil || runs < 1 {
			return nil, fmt.Errorf("line %d: the number of runs %q is not a whole number above zero", n, f[1])
		}
		if _, dup := allowed[f[0]]; dup {
			return nil, fmt.Errorf("line %d: %s is named twice", n, f[0])
		}
		allowed[f[0]] = Allowance{Runs: runs, Reason: strings.Join(f[2:], " ")}
	}
	return allowed, sc.Err()
}

func repositoryRoot() (string, error) {
	out, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return "", fmt.Errorf("find the repository root with git: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}

func run(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("helm-dep-direct", flag.ContinueOnError)
	flags.SetOutput(stderr)
	root := flags.String("root", "", "repository root (default: the root Git reports)")
	allowedPath := flags.String("allowed", "", "the allow-list (default: <root>/"+AllowedFile+")")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *root == "" {
		r, err := repositoryRoot()
		if err != nil {
			say(stderr, "helm-dep-direct: %v\n", err)
			return 2
		}
		*root = r
	}
	if *allowedPath == "" {
		*allowedPath = filepath.Join(*root, filepath.FromSlash(AllowedFile))
	}
	f, err := os.Open(*allowedPath) // #nosec G304 -- the allow-list of the tree or the one the flag names
	if err != nil {
		say(stderr, "helm-dep-direct: cannot read the allow-list: %v\n", err)
		return 2
	}
	allowed, err := ParseAllowed(f)
	_ = f.Close()
	if err != nil {
		say(stderr, "helm-dep-direct: %s: %v\n", *allowedPath, err)
		return 2
	}
	runs, findings, err := Check(*root, allowed)
	if err != nil {
		say(stderr, "helm-dep-direct: cannot read the tree: %v\n", err)
		return 2
	}
	for _, fd := range findings {
		say(stdout, "%s\n", fd)
	}
	if len(findings) > 0 {
		say(stdout, "helm-dep-direct: FAIL - %d finding(s)\n", len(findings))
		return 1
	}
	total := 0
	for _, ns := range runs {
		total += len(ns)
	}
	say(stdout, "helm-dep-direct: PASS - no file under %s and no chart test a workflow runs by its path runs helm dependency build or update, or --dependency-update, outside %s, except the %d run(s) in %d allowed file(s)\n", strings.Join(Roots, ", "), Script, total, len(allowed))
	return 0
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// say writes one line of the report; a failed write cannot change the verdict, which is
// the exit code.
func say(w io.Writer, format string, args ...any) {
	_, _ = fmt.Fprintf(w, format, args...)
}
