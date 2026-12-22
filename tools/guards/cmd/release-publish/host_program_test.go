package main

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// The host workflows of the runners (scripts/ci-runner/host-jobs.txt) run on the machine itself,
// beside the light workflows of other pull requests, and share its program folders. A program
// that is written in place cannot be started while it is written: registry-drain.yaml ran
// `sudo wget -qO /usr/local/bin/yq`, and the workflow that started yq in that second died with
// "yq: Text file busy". A host workflow writes a new file beside the program, under a name that
// starts with a dot, and renames it into place. (In this package because the runner tool's own
// tests see only scripts/ci-runner, never .github/workflows; see runner_dispatch_test.go.)

var (
	sharedProgramRE = regexp.MustCompile(`^(?:-[A-Za-z]*[OoC]|--(?:output|output-document|directory|target-directory)=)?/usr/(?:local/)?s?bin(?:/([^/]*))?$`)
	calledRE        = regexp.MustCompile(`(?m)^\s*(?:-\s+)?uses:\s*\./\.github/workflows/([A-Za-z0-9._-]+)`)
	commandEndRE    = regexp.MustCompile(`&&|\|\||[;|]`)
	redirectRE      = regexp.MustCompile(`&?>>?\s*`)
)

// inPlaceWrites returns the commands of a workflow that write a program of a shared folder under
// its own name.
func inPlaceWrites(text string) []string {
	var out []string
	text = strings.ReplaceAll(text, "\\\n", " ")
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		for _, command := range commandEndRE.Split(line, -1) {
			if writesInPlace(command) {
				out = append(out, strings.Join(strings.Fields(command), " "))
			}
		}
	}
	return out
}

func writesInPlace(command string) bool {
	words := strings.Fields(redirectRE.ReplaceAllString(strings.NewReplacer(`"`, "", `'`, "").Replace(command), " > "))
	verb := ""
	for i, w := range words {
		switch w {
		case "wget", "curl", "tee", "tar", "unzip", "dd", "go", "install", "cp", "ln":
			if verb == "" {
				verb = w
			}
		}
		m := sharedProgramRE.FindStringSubmatch(strings.TrimPrefix(w, "of="))
		if m == nil || strings.HasPrefix(m[1], ".") {
			continue
		}
		if i > 0 && words[i-1] == ">" {
			return true
		}
		switch verb {
		case "":
		case "install", "cp", "ln":
			// The target is the last word, or the folder of -t.
			if i == len(words)-1 || words[i-1] == "-t" || strings.HasPrefix(w, "-") {
				return true
			}
		default:
			return true
		}
	}
	return false
}

// hostWorkflows are the workflows of host-jobs.txt and the ones they call.
func hostWorkflows(t *testing.T) map[string]string {
	t.Helper()
	var next []string
	for _, l := range strings.Split(runnerFile(t, "host-jobs.txt"), "\n") {
		if f := strings.Fields(l); len(f) > 1 && !strings.HasPrefix(f[0], "#") {
			next = append(next, f[0])
		}
	}
	texts := map[string]string{}
	for len(next) > 0 {
		wf := next[0]
		next = next[1:]
		if _, ok := texts[wf]; ok {
			continue
		}
		b, err := os.ReadFile(filepath.Join("..", "..", "..", "..", ".github", "workflows", wf)) // #nosec G304 -- a workflow of this repository
		if err != nil {
			t.Fatal(err)
		}
		texts[wf] = string(b)
		for _, m := range calledRE.FindAllStringSubmatch(string(b), -1) {
			next = append(next, m[1])
		}
	}
	return texts
}

func TestAHostWorkflowRenamesAProgramIntoPlace(t *testing.T) {
	texts := hostWorkflows(t)
	for _, wf := range []string{"registry-drain.yaml", "foundation-gate.yaml"} {
		if texts[wf] == "" {
			t.Errorf("%s runs on the machine and is not read here", wf)
		}
	}
	names := make([]string, 0, len(texts))
	for wf := range texts {
		names = append(names, wf)
	}
	sort.Strings(names)
	for _, wf := range names {
		for _, c := range inPlaceWrites(texts[wf]) {
			t.Errorf("%s runs on the machine beside other workflows and writes a shared program in place: %s\n(write /usr/local/bin/.<name>.$$ and rename it with mv -f)", wf, c)
		}
	}
}

func TestInPlaceWritesAreFound(t *testing.T) {
	for _, bad := range []string{
		"sudo wget -qO /usr/local/bin/yq https://example.test/yq",
		"sudo wget -q https://example.test/yq -O /usr/local/bin/yq",
		"sudo wget -qO /usr/local/bin/yq \\\n  https://example.test/yq",
		"sudo curl -fsSLo \"/usr/local/bin/cosign\" https://example.test/cosign",
		"curl -fsSL https://example.test/a | sudo tar -xz -C /usr/local/bin oras",
		"curl -fsSL https://example.test/a | sudo tar -xz --directory=/usr/bin oras",
		"sudo install -m 0755 \"$d/yq\" /usr/local/bin/yq",
		"sudo install -m 0755 -t /usr/local/bin \"$d/yq\"",
		"cp yq /usr/local/bin/",
		"cat yq | sudo tee /usr/local/bin/yq > /dev/null",
		"cat yq >/usr/local/bin/yq",
	} {
		if len(inPlaceWrites(bad)) != 1 {
			t.Errorf("not found: %s", bad)
		}
	}
	for _, good := range []string{
		"sudo install -m 0755 \"$d/yq\" \"/usr/local/bin/.yq.$$\"\nsudo mv -f \"/usr/local/bin/.yq.$$\" /usr/local/bin/yq",
		"# sudo wget -qO /usr/local/bin/yq https://example.test/yq",
		"cp /usr/local/bin/yq \"$RUNNER_TEMP/yq\"",
		"/usr/local/bin/yq --version > \"$RUNNER_TEMP/version\"",
	} {
		if got := inPlaceWrites(good); len(got) != 0 {
			t.Errorf("no write in place, but found: %q", got)
		}
	}
}
