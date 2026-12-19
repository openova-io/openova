// Command provider-hard-zero holds seven directories at hard zero for the provider-leak
// scanner: no shared file under them may name a cloud provider. They are the API
// (products/catalyst/bootstrap/api/), the console (products/catalyst/bootstrap/ui/), the shared
// template (infra/providers/_shared/), the shared kit (clusters/_template/bootstrap-kit/), core/,
// the Cilium chart (platform/cilium/) and the claims chart (platform/crossplane-claims/).
//
// The scanner (python3 scripts/check-provider-leaks.py --check) fails a shared file whose count
// of lines that name a provider is above its line in the baseline scripts/provider-leak-baseline.tsv,
// and a shared file with a count and no line. So a directory is at hard zero when the baseline
// holds no line under it, and this guard fails each such line: the way out of a finding is to
// move the code into its plug-in path or remove the provider name, never to keep a baseline line.
// Plug-in paths (allow) and the legacy list of the scanner are judged by the scanner itself.
//
// It reads the baseline (one line per file, <path><TAB><count>) and the files Git tracks under
// the root (git ls-files). A directory of the list under which Git tracks no file is a finding
// too: the list names a directory that is gone or misspelt, and would hold nothing at zero.
//
// Exit 0: no baseline line under a directory of the list, and each holds tracked files (the
// summary line counts both). Exit 1: a finding, each named on its own line. Exit 2: the root,
// the baseline or the list of files cannot be read, a baseline line is not <path><TAB><count>,
// or Git tracks no file at all.
package main

import (
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

const name = "provider-hard-zero"

// baselinePath is the ratchet file of the provider-leak scanner, relative to the root.
const baselinePath = "scripts/provider-leak-baseline.tsv"

// hardZero lists the directories at hard zero, each ending in a slash.
var hardZero = []string{
	"products/catalyst/bootstrap/api/",
	"products/catalyst/bootstrap/ui/",
	"infra/providers/_shared/",
	"clusters/_template/bootstrap-kit/",
	"core/",
	"platform/cilium/",
	"platform/crossplane-claims/",
}

// entry is one line of the baseline: a path, a tab and a count.
var entry = regexp.MustCompile(`^([^\t]+)\t([0-9]+)$`)

// listFiles returns the files Git tracks under root, as paths relative to it.
func listFiles(root string) ([]string, error) {
	cmd := exec.Command("git", "ls-files", "-z")
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	var files []string
	for _, f := range strings.Split(string(out), "\x00") {
		if f != "" {
			files = append(files, f)
		}
	}
	return files, nil
}

// under returns the directory of dirs that holds path, or "".
func under(path string, dirs []string) string {
	for _, d := range dirs {
		if strings.HasPrefix(path, d) {
			return d
		}
	}
	return ""
}

// judge reads the baseline and the tracked files against the directories and returns the lines
// to print and the exit code.
func judge(baseline []byte, tracked, dirs []string) ([]string, int) {
	if len(tracked) == 0 {
		return []string{"Git tracks no file under the root"}, 2
	}
	var findings []string
	lines := 0
	text := strings.TrimSuffix(string(baseline), "\n")
	for i, l := range strings.Split(text, "\n") {
		if text == "" {
			break // an empty baseline: no shared file names a provider anywhere
		}
		m := entry.FindStringSubmatch(l)
		if m == nil {
			return []string{fmt.Sprintf("%s:%d: %q is not <path><TAB><count>", baselinePath, i+1, l)}, 2
		}
		lines++
		if d := under(m[1], dirs); d != "" {
			findings = append(findings, fmt.Sprintf("%s:%d: %s %s: a baseline line in the hard-zero directory %s; "+
				"move the code into its plug-in path or remove the provider name, then remove the line",
				baselinePath, i+1, m[1], m[2], d))
		}
	}
	files := 0
	for _, d := range dirs {
		n := 0
		for _, f := range tracked {
			if strings.HasPrefix(f, d) {
				n++
			}
		}
		if n == 0 {
			findings = append(findings, "hard-zero directory "+d+": Git tracks no file under it; "+
				"correct or remove its entry in main.go")
		}
		files += n
	}
	if len(findings) > 0 {
		return append(findings, fmt.Sprintf("%d finding(s) for %d hard-zero directories", len(findings), len(dirs))), 1
	}
	return []string{fmt.Sprintf("%d hard-zero directories (%d tracked files) hold none of the %d baseline lines",
		len(dirs), files, lines)}, 0
}

func main() {
	root := flag.String("root", "", "the repository root (default: the top of the Git work tree of the current folder)")
	flag.Parse()
	if *root == "" {
		out, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
		if err != nil {
			fmt.Println(name + ": cannot find the repository root: " + err.Error())
			os.Exit(2)
		}
		*root = strings.TrimSpace(string(out))
	}
	lines, code := run(*root)
	for _, l := range lines {
		fmt.Println(name + ": " + l)
	}
	os.Exit(code)
}

// run reads the baseline and the tracked files of the tree at root and judges them.
func run(root string) ([]string, int) {
	baseline, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(baselinePath))) // #nosec G304 -- the baseline of the tree is the input of the guard
	if err != nil {
		return []string{"cannot read the baseline: " + err.Error()}, 2
	}
	files, err := listFiles(root)
	if err != nil {
		return []string{"cannot list the files of the tree: " + err.Error()}, 2
	}
	return judge(baseline, files, hardZero)
}
