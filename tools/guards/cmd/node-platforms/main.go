// Command node-platforms holds that every image of this repository that a
// DaemonSet of the kit runs is built for linux/amd64 and linux/arm64.
//
// A DaemonSet runs on every node. A node whose processor its image does not
// know never becomes Ready, so one image of one platform keeps every machine
// of the other out of a Sovereign.
//
// Input: a render of the kit, written by
//
//	KIT_RENDER_DIR=<dir> bash scripts/check-freshprov-image-registry.sh --list-images
//
// one file <n>.<chart>.<namespace>.jsonl a release, one JSON object a line.
// For each image ghcr.io/openova-io/... of a container or an init container of
// a DaemonSet there, it finds the steps under .github/workflows that publish
// it (docker/build-push-action with push not false, or docker buildx build
// with an --output) and judges:
//
//   - at least one step publishes it, and each names both platforms;
//   - no ARG TARGETARCH of the container file has a default: the default wins
//     over the platform being built, and the arm64 image then holds an amd64
//     program under an arm64 name;
//   - no GOARCH of the container file is written out;
//   - a stage that runs on the build machine ($BUILDPLATFORM) and compiles Go
//     compiles for the platform being built (GOARCH from TARGETARCH).
//
// Any of these is a finding (exit 1). It stops (exit 2) when the render or a
// workflow cannot be read, or the render holds no such image.
//
// Not covered, by design: what a registry holds, and an image that only a
// Deployment or a Job runs, which the scheduler can keep off a node.
// release-build reads both for every image that the kit installs, the images
// of other projects included (core/cmd/sovereign-ops/internal/releasebuild,
// nodeplatforms.go).
//
// Usage, from tools/guards:
//
//	go run ./cmd/node-platforms -render <dir> [-root <repository>]
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

var platforms = []string{"linux/amd64", "linux/arm64"}

// first is where the images of this repository are published.
const first = "ghcr.io/openova-io/"

type podSpec struct {
	Containers     []struct{ Image string } `json:"containers"`
	InitContainers []struct{ Image string } `json:"initContainers"`
}

type daemonSet struct {
	Kind     string `json:"kind"`
	Metadata struct {
		Name string `json:"name"`
	} `json:"metadata"`
	Spec struct {
		Template struct {
			Spec podSpec `json:"spec"`
		} `json:"template"`
	} `json:"spec"`
}

// readRender returns the repository of each image of this repository that a
// DaemonSet of the render runs, with the DaemonSets that run it.
func readRender(dir string) (map[string]map[string]bool, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("%s holds no release render (*.jsonl)", dir)
	}
	repos := map[string]map[string]bool{}
	for _, f := range files {
		if err := readFile(f, repos); err != nil {
			return nil, err
		}
	}
	return repos, nil
}

func readFile(f string, repos map[string]map[string]bool) error {
	fh, err := os.Open(f) // #nosec G304 -- the path is the guard's own input
	if err != nil {
		return err
	}
	defer func() { _ = fh.Close() }()
	chart := "?"
	if parts := strings.Split(filepath.Base(f), "."); len(parts) > 2 {
		chart = parts[1]
	}
	sc := bufio.NewScanner(fh)
	sc.Buffer(make([]byte, 0, 1<<20), 64<<20)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line == "null" {
			continue
		}
		var head struct {
			Kind string `json:"kind"`
		}
		if err := json.Unmarshal([]byte(line), &head); err != nil {
			return fmt.Errorf("%s:%d: not a JSON object: %v", f, n, err)
		}
		if head.Kind != "DaemonSet" {
			continue
		}
		var d daemonSet
		if err := json.Unmarshal([]byte(line), &d); err != nil {
			return fmt.Errorf("%s:%d: not a DaemonSet: %v", f, n, err)
		}
		pod := d.Spec.Template.Spec
		for _, c := range append(pod.InitContainers, pod.Containers...) {
			if !strings.HasPrefix(c.Image, first) {
				continue
			}
			repo := repository(c.Image)
			if repos[repo] == nil {
				repos[repo] = map[string]bool{}
			}
			repos[repo][chart+" DaemonSet "+d.Metadata.Name] = true
		}
	}
	return sc.Err()
}

// repository cuts the digest and the tag off an image.
func repository(image string) string {
	image, _, _ = strings.Cut(image, "@")
	if i := strings.LastIndex(image, ":"); i > strings.LastIndex(image, "/") {
		image = image[:i]
	}
	return image
}

// step is one step of a workflow, its variables filled in.
type step struct {
	workflow string
	line     int
	text     string
}

var (
	stepRE   = regexp.MustCompile(`^(\s*)- (name|id|uses|run|if|env|with):`)
	valueRE  = regexp.MustCompile(`^\s*([A-Za-z_][A-Za-z0-9_]*):\s+["']?([^"'\s]+)["']?\s*$`)
	varRE    = regexp.MustCompile(`\$\{\{\s*env\.([A-Za-z_][A-Za-z0-9_]*)\s*\}\}|\$\{([A-Za-z_][A-Za-z0-9_]*)\}|\$([A-Za-z_][A-Za-z0-9_]*)`)
	pushRE   = regexp.MustCompile(`(?m)^\s*push:\s*(.+?)\s*$`)
	outputRE = regexp.MustCompile(`push=\S`)
	platRE   = regexp.MustCompile(`(?:--platform[= ]|\bplatforms:\s*)["']?([A-Za-z0-9/,_-]+)`)
	fileRE   = regexp.MustCompile(`(?m)(?:--file[= ]|^\s*file:\s*)["']?([^"'\s]+)`)
	imageRE  = regexp.MustCompile(regexp.QuoteMeta(first) + `[A-Za-z0-9._/-]*[A-Za-z0-9_]`)
)

// publishing returns the steps of a workflow that publish an image.
func publishing(name, text string) []step {
	vars := map[string]string{}
	lines := strings.Split(text, "\n")
	for _, l := range lines {
		if m := valueRE.FindStringSubmatch(l); m != nil {
			if _, known := vars[m[1]]; !known {
				vars[m[1]] = m[2]
			}
		}
	}
	var all []step
	open := false
	indent := 0
	for i, l := range lines {
		if m := stepRE.FindStringSubmatch(l); m != nil && (!open || len(m[1]) <= indent) {
			all = append(all, step{workflow: name, line: i + 1})
			open, indent = true, len(m[1])
		} else if open && strings.TrimSpace(l) != "" && len(l)-len(strings.TrimLeft(l, " ")) <= indent {
			open = false
		}
		if open && !strings.HasPrefix(strings.TrimSpace(l), "#") {
			all[len(all)-1].text += fill(l, vars) + "\n"
		}
	}
	var out []step
	for _, s := range all {
		if publishes(s.text) {
			out = append(out, s)
		}
	}
	return out
}

func fill(line string, vars map[string]string) string {
	return varRE.ReplaceAllStringFunc(line, func(v string) string {
		m := varRE.FindStringSubmatch(v)
		if val, ok := vars[m[1]+m[2]+m[3]]; ok {
			return val
		}
		return v
	})
}

func publishes(text string) bool {
	if strings.Contains(text, "docker/build-push-action") {
		m := pushRE.FindStringSubmatch(text)
		return m != nil && m[1] != "false" || m == nil && outputRE.MatchString(text)
	}
	return strings.Contains(text, "buildx build") && (outputRE.MatchString(text) || strings.Contains(text, "--push"))
}

func names(text, repo string) bool {
	for _, m := range imageRE.FindAllString(text, -1) {
		if m == repo {
			return true
		}
	}
	return false
}

// missing returns the platforms the step does not build for. A build that
// names none builds for the machine it runs on alone.
func missing(text string) []string {
	built := map[string]bool{}
	for _, m := range platRE.FindAllStringSubmatch(text, -1) {
		for _, p := range strings.Split(m[1], ",") {
			built[p] = true
		}
	}
	var out []string
	for _, p := range platforms {
		if !built[p] {
			out = append(out, p)
		}
	}
	return out
}

var (
	fromRE    = regexp.MustCompile(`(?i)^FROM\s`)
	archArgRE = regexp.MustCompile(`(?i)^ARG\s+(TARGETARCH|TARGETPLATFORM)=`)
	goarchRE  = regexp.MustCompile(`\bGOARCH=("?\$\{?TARGETARCH\}?"?|\S+)`)
	goBuildRE = regexp.MustCompile(`\bgo\s+(build|install)\b`)
)

// judgeFile returns what in a container file would put a program of one
// platform into the image of the other.
func judgeFile(text string) []string {
	var out []string
	text = strings.ReplaceAll(text, "\\\n", " ")
	onBuilder, stage := false, ""
	for _, l := range strings.Split(text, "\n") {
		l = strings.TrimSpace(l)
		if strings.HasPrefix(l, "#") {
			continue
		}
		if fromRE.MatchString(l) {
			stage, onBuilder = l, strings.Contains(l, "BUILDPLATFORM")
			continue
		}
		if m := archArgRE.FindStringSubmatch(l); m != nil {
			out = append(out, fmt.Sprintf("ARG %s has a default, which wins over the platform being built", m[1]))
		}
		target := false
		for _, m := range goarchRE.FindAllStringSubmatch(l, -1) {
			if strings.Contains(m[1], "TARGETARCH") {
				target = true
			} else {
				out = append(out, fmt.Sprintf("GOARCH=%s is written out: the program is the same for both platforms", m[1]))
			}
		}
		if onBuilder && goBuildRE.MatchString(l) && !target {
			out = append(out, fmt.Sprintf("the stage %q runs on the build machine and compiles without GOARCH=${TARGETARCH}", stage))
		}
	}
	return out
}

func judge(root string, repos map[string]map[string]bool) ([]string, error) {
	files, err := filepath.Glob(filepath.Join(root, ".github", "workflows", "*.y*ml"))
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("%s holds no workflow", root)
	}
	var steps []step
	for _, f := range files {
		b, err := os.ReadFile(f) // #nosec G304 -- a workflow of the repository
		if err != nil {
			return nil, err
		}
		if strings.Contains(string(b), first) {
			steps = append(steps, publishing(filepath.Base(f), string(b))...)
		}
	}
	var findings []string
	for repo, sets := range repos {
		who := repo + " (" + strings.Join(sorted(sets), ", ") + ")"
		built := false
		for _, s := range steps {
			if !names(s.text, repo) {
				continue
			}
			built = true
			at := fmt.Sprintf("%s: %s:%d", who, s.workflow, s.line)
			if gone := missing(s.text); len(gone) > 0 {
				findings = append(findings, fmt.Sprintf("%s does not build for %s: a node of that platform never becomes Ready", at, strings.Join(gone, ", ")))
			}
			m := fileRE.FindStringSubmatch(s.text)
			if m == nil {
				findings = append(findings, at+" names no container file (file:)")
				continue
			}
			b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(m[1]))) // #nosec G304 -- the file the workflow builds
			if err != nil {
				return nil, err
			}
			for _, f := range judgeFile(string(b)) {
				findings = append(findings, fmt.Sprintf("%s: %s: %s", who, m[1], f))
			}
		}
		if !built {
			findings = append(findings, who+": no step of a workflow publishes it")
		}
	}
	sort.Strings(findings)
	return findings, nil
}

func sorted(set map[string]bool) []string {
	var out []string
	for s := range set {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

func run(args []string, out, errw io.Writer) int {
	fl := flag.NewFlagSet("node-platforms", flag.ContinueOnError)
	fl.SetOutput(errw)
	dir := fl.String("render", "", "render of the kit (KIT_RENDER_DIR of scripts/check-freshprov-image-registry.sh --list-images)")
	root := fl.String("root", "", "repository root (default: git rev-parse --show-toplevel)")
	if err := fl.Parse(args); err != nil {
		return 2
	}
	if *dir == "" || fl.NArg() != 0 {
		say(errw, "usage: node-platforms -render <dir> [-root <repository>]\n")
		return 2
	}
	if *root == "" {
		b, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
		if err != nil {
			say(errw, "node-platforms: no -root and no git repository: %v\n", err)
			return 2
		}
		*root = strings.TrimSpace(string(b))
	}
	repos, err := readRender(*dir)
	if err != nil {
		say(errw, "node-platforms: cannot read the render: %v\n", err)
		return 2
	}
	if len(repos) == 0 {
		say(errw, "node-platforms: no DaemonSet of the render %s runs an image of this repository: nothing to judge\n", *dir)
		return 2
	}
	findings, err := judge(*root, repos)
	if err != nil {
		say(errw, "node-platforms: %v\n", err)
		return 2
	}
	for _, f := range findings {
		say(out, "FAIL %s\n", f)
	}
	say(out, "node-platforms: %d finding(s); %d image(s) of this repository run in the DaemonSets of the kit\n", len(findings), len(repos))
	if len(findings) > 0 {
		return 1
	}
	return 0
}

func say(w io.Writer, format string, args ...any) { _, _ = fmt.Fprintf(w, format, args...) }
