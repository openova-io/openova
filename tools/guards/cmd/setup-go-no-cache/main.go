// Command setup-go-no-cache holds that no step that uses actions/setup-go archives the
// Go caches of its machine at the end of its job.
//
// actions/setup-go has a post step (its action.yml: post: dist/cache-save/index.js,
// post-if: success()) that, while its input cache is true (the default), runs `go env
// GOMODCACHE GOCACHE`, archives both folders with tar and zstd and uploads the archive to
// the cache service. On this repository's runners those folders are many GB: the job
// "Platform pods admitted + charged to the right quota on real apiserver" of
// preflight-org-platform-scope.yaml restored 10,238 MB ("Cache restored from key:
// setup-go-linux-x64-..."), passed its test, and then timed out in "Post Set up Go" at
// `/usr/bin/tar --posix -cf cache.tzst ... --use-compress-program zstdmt` ("[ownci] result
// timedout after 1500s"; pull requests 11013 and 11036). The post step skips the save
// only when the key the service matched equals setup-go's own key, which holds RUNNER_OS
// ("Linux"), while act's cache service keeps keys in lower case (pkg/artifactcache/
// handler.go of act v0.2.98), as the matched key in that log shows.
//
// With cache: false the post step saves nothing (cache-save.ts: run() archives only when
// core.getBooleanInput('cache') is true) and the main step restores nothing (main.ts:
// if (cache && isCacheFeatureAvailable())).
//
// Rules, each shown to fail by main_test.go:
//
//	C1  every step that uses actions/setup-go has a with: that holds cache: false
//	    (false, False or FALSE, quoted or not: the words core.getBooleanInput reads as
//	    false); no with:, no cache:, another value or an expression fails;
//	C2  a line that names actions/setup-go@ outside a comment and is not the uses: line
//	    of a block step (a step written as a flow mapping) fails: it cannot be read;
//	C3  at least one step that uses actions/setup-go is read (none is exit 2, never a
//	    pass).
//
// It reads every .yml and .yaml file under .github (workflows and local actions). What it
// cannot see: setup-go used through a workflow or action of another repository, a step's
// if:, and a with: written as a flow mapping (it fails as C1, never passes).
//
// Usage (from tools/guards): go run ./cmd/setup-go-no-cache [--root <repository root>]
// Exit 0 when every rule holds, 1 when one does not, 2 when the tree cannot be read.
package main

import (
	"bytes"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"regexp"
	"strings"
)

// Dir is the folder whose YAML files are read.
const Dir = ".github"

var (
	// The uses: line of a block step that uses setup-go: its indent, and the dash when the
	// line opens the step.
	usesRE = regexp.MustCompile(`(?i)^( *)(- +)?uses: *["']?actions/setup-go@`)
	// Any mention of setup-go as an action reference.
	nameRE = regexp.MustCompile(`(?i)actions/setup-go@`)
	// The values core.getBooleanInput reads as false.
	falseRE = regexp.MustCompile(`^(false|False|FALSE)$`)
)

// Finding is one rule that does not hold.
type Finding struct {
	Rule, Where, Text string
}

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func run(args []string, out, errw io.Writer) int {
	flags := flag.NewFlagSet("setup-go-no-cache", flag.ContinueOnError)
	flags.SetOutput(errw)
	root := flags.String("root", "", "the repository root (default: the top of the Git tree of the working folder)")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *root == "" {
		top, err := git(".", "rev-parse", "--show-toplevel")
		if err != nil {
			say(errw, "setup-go-no-cache: cannot find the repository root: %v\n", err)
			return 2
		}
		*root = strings.TrimSpace(top)
	}
	steps, files, found, err := Check(os.DirFS(*root))
	if err != nil {
		say(errw, "setup-go-no-cache: %v\n", err)
		return 2
	}
	if steps == 0 && len(found) == 0 {
		say(errw, "setup-go-no-cache: no step that uses actions/setup-go was read in %d files under %s: nothing was measured\n", files, Dir)
		return 2
	}
	for _, f := range found {
		say(out, "FAIL %s %s: %s\n", f.Rule, f.Where, f.Text)
	}
	if len(found) > 0 {
		say(out, "setup-go-no-cache: %d findings, %d steps that use actions/setup-go in %d files read. Give each step `cache: false` under its with: (its post step otherwise archives GOMODCACHE and GOCACHE, many GB on the runners, at the end of the job).\n", len(found), steps, files)
		return 1
	}
	say(out, "setup-go-no-cache: OK, %d steps that use actions/setup-go in %d files read, each with cache: false\n", steps, files)
	return 0
}

// Check reads every YAML file under Dir and returns the number of setup-go steps read,
// the number of files read and the findings.
func Check(fsys fs.FS) (steps, files int, found []Finding, err error) {
	err = fs.WalkDir(fsys, Dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(p, ".yml") && !strings.HasSuffix(p, ".yaml") {
			return nil
		}
		b, err := fs.ReadFile(fsys, p)
		if err != nil {
			return err
		}
		files++
		n, f := scan(p, string(b))
		steps += n
		found = append(found, f...)
		return nil
	})
	return steps, files, found, err
}

// scan returns the number of setup-go steps of one file and its findings.
func scan(p, text string) (int, []Finding) {
	lines := strings.Split(text, "\n")
	n := 0
	var found []Finding
	for i, l := range lines {
		if !nameRE.MatchString(uncomment(l)) {
			continue
		}
		where := fmt.Sprintf("%s:%d", p, i+1)
		m := usesRE.FindStringSubmatch(l)
		if m == nil {
			found = append(found, Finding{"C2", where, "a use of actions/setup-go this guard cannot read (write the step as a block, its uses: on a line of its own): " + compact(l)})
			continue
		}
		n++
		if msg := cacheOff(lines, i, len(m[1])+len(m[2]), m[2] != ""); msg != "" {
			found = append(found, Finding{"C1", where, msg})
		}
	}
	return n, found
}

// cacheOff returns "" when the step whose uses: line is lines[i], with its keys at column
// k, has a with: that holds cache: false, and what is wrong otherwise.
func cacheOff(lines []string, i, k int, dash bool) string {
	start := i
	if !dash {
		for start = i - 1; ; start-- {
			if start < 0 {
				return "the start of its step (a line `- ` at its column) cannot be found"
			}
			l := lines[start]
			if skip(l) {
				continue
			}
			if _, ok := keyAt(l, k); ok && strings.TrimSpace(l[:k]) == "-" {
				break
			}
			if indent(l) < k {
				return "the start of its step (a line `- ` at its column) cannot be found"
			}
		}
	}
	end := len(lines)
	for j := start + 1; j < len(lines); j++ {
		if !skip(lines[j]) && indent(lines[j]) < k {
			end = j
			break
		}
	}
	with := -1
	for j := start; j < end; j++ {
		s, ok := keyAt(lines[j], k)
		if !ok {
			continue
		}
		switch t := uncomment(s); {
		case t == "with:":
			with = j
		case strings.HasPrefix(t, "with:"):
			return "its with: is written on one line (" + compact(t) + "): write it as a block that holds cache: false"
		}
	}
	if with < 0 {
		return "the step has no with:, so cache is true (the default) and its post step archives the Go caches"
	}
	child := -1
	for j := with + 1; j < end; j++ {
		if skip(lines[j]) {
			continue
		}
		if indent(lines[j]) <= k {
			break
		}
		if child < 0 {
			child = indent(lines[j])
		}
		if indent(lines[j]) != child {
			continue
		}
		t := uncomment(lines[j])
		if !strings.HasPrefix(t, "cache:") {
			continue
		}
		v := strings.TrimSpace(strings.TrimPrefix(t, "cache:"))
		if len(v) >= 2 && (v[0] == '\'' || v[0] == '"') && v[len(v)-1] == v[0] {
			v = v[1 : len(v)-1]
		}
		if falseRE.MatchString(v) {
			return ""
		}
		return fmt.Sprintf("cache: %s, want false: its post step archives the Go caches unless cache is false", v)
	}
	return "its with: holds no cache:, so cache is true (the default) and its post step archives the Go caches"
}

// keyAt returns the text of a line from column k when a key of the mapping at column k
// starts there (the line is indented to k, or is the dash line that opens the item).
func keyAt(l string, k int) (string, bool) {
	if len(l) <= k || l[k] == ' ' {
		return "", false
	}
	if pre := strings.TrimSpace(l[:k]); pre != "" && pre != "-" {
		return "", false
	}
	return l[k:], true
}

// uncomment returns a line without its YAML comment, trimmed.
func uncomment(l string) string {
	t := strings.TrimSpace(l)
	if strings.HasPrefix(t, "#") {
		return ""
	}
	if i := strings.Index(t, " #"); i >= 0 {
		t = t[:i]
	}
	return strings.TrimSpace(t)
}

func skip(l string) bool { return uncomment(l) == "" }

func indent(l string) int { return len(l) - len(strings.TrimLeft(l, " ")) }

func compact(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 120 {
		s = s[:117] + "..."
	}
	return s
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
