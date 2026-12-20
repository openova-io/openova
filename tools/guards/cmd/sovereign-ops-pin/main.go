// Command sovereign-ops-pin refuses a release cut whose hand-over tool image is split or stale.
//
// The image ghcr.io/openova-io/openova/sovereign-ops is built by
// .github/workflows/build-sovereign-ops.yaml from a commit of main that changes one of the
// workflow's push paths, and that run pins the commit's short hash at every path its deploy-bump
// step names (eight today). Four are kit manifests, pinned on main at once; four are chart values,
// whose pin the release chain holds on release/pending until a cut applies it (FND-143).
//
// The cut runs this command as one of its guards (CUT_GUARDS of scripts/release-candidate.sh) in
// the checkout of its own commit, with CUT_BASE set to the commit the cut starts from: main's head,
// the parent of the cut's commit. The pins are read from the checkout, where the held pins are
// applied: the tree the cut pushes, never main's copy of a held line, which still reads the pin of
// the build before. The code is judged in the history of CUT_BASE, never of the cut's own commit:
// what that commit writes (the held pins, the versions of the charts it releases, the catalogue) is
// the release's own lines, not code of the image. Of those files one lies on a push path, the
// catalogue the cut regenerates (releaseOwned); it is left out of the judged paths too, so that an
// earlier cut's commit on main does not age the image either. Without CUT_BASE (a run by hand) the
// history of HEAD is judged.
//
// It refuses (exit 1) when a site has no pin line or more than one, when the sites do not all name
// one commit, when that commit is not in the history of the base, or when a commit of the base's
// history that changes a push path of the workflow is not the pinned commit or an ancestor of it:
// the image then lacks code the cut ships, and the workflow must run on main before the cut. Exit 2:
// the workflow, a site, a pin, the base or Git could not be read. The report goes to stderr, because
// the cut shows a guard's stderr only.
//
//	cd tools/guards && go run ./cmd/sovereign-ops-pin [-repo <dir>] [-workflow <path>] [-base <commit>]
package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

const deployBump = "uses: ./.github/actions/deploy-bump"

// releaseOwned are the files on a push path of the workflow that a release cut writes: the
// catalog-json site of the lockstep table of release-cut, which the cut regenerates with every chart
// it releases. The image does not hold it (core/cmd/sovereign-ops/Containerfile copies no folder it
// is in, and neither program it builds imports its package), and the cut's commit is marked
// [skip ci], so it starts no build: a change of it is no reason for a new image.
var releaseOwned = []string{"products/catalyst/bootstrap/api/internal/catalog/blueprints.json"}

// pinRE are the two line shapes the workflow's step "Pin the image in the slot of the Sovereign
// object writer" rewrites: the newTag of a kit manifest and the marked tag of a chart's values.
var pinRE = []*regexp.Regexp{
	regexp.MustCompile(`^\s*newTag:\s*([0-9a-f]{7,40})\s*$`),
	regexp.MustCompile(`^\s*tag:\s*"([0-9a-f]{7,40})"\s+#\s*sovereign-ops pin\s*$`),
}

func main() { os.Exit(run(os.Args[1:], os.Stderr)) }

func run(args []string, w io.Writer) int {
	fs := flag.NewFlagSet("sovereign-ops-pin", flag.ContinueOnError)
	fs.SetOutput(w)
	repo := fs.String("repo", "", "the checkout to judge (default: the repository of the current directory)")
	workflow := fs.String("workflow", ".github/workflows/build-sovereign-ops.yaml", "the image's build workflow, from the checkout's root")
	base := fs.String("base", "", "the commit the cut starts from (default: $CUT_BASE, which the cut sets; without it HEAD)")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		say(w, "usage: sovereign-ops-pin [-repo <dir>] [-workflow <path>] [-base <commit>]\n")
		return 2
	}
	if *base == "" {
		*base = os.Getenv("CUT_BASE")
	}
	if *base == "" {
		*base = "HEAD"
	}
	report, refused, err := judge(*repo, *workflow, *base)
	if err != nil {
		say(w, "sovereign-ops-pin: could not be measured: %v\n", err)
		return 2
	}
	say(w, "%s", report)
	if refused {
		return 1
	}
	return 0
}

type pinAt struct{ at, tag string }

func judge(root, workflow, base string) (string, bool, error) {
	if root == "" {
		top, err := git(".", "rev-parse", "--show-toplevel")
		if err != nil {
			return "", false, err
		}
		root = top
	}
	data, err := os.ReadFile(filepath.Clean(filepath.Join(root, workflow)))
	if err != nil {
		return "", false, err
	}
	lines := strings.Split(string(data), "\n")
	paths := pushPaths(lines)
	if len(paths) == 0 {
		return "", false, fmt.Errorf("%s: no path under on.push.paths", workflow)
	}
	sites, err := pinSites(lines)
	if err != nil {
		return "", false, fmt.Errorf("%s: %v", workflow, err)
	}

	var pins []pinAt
	var bad []string
	for _, s := range sites {
		text, err := os.ReadFile(filepath.Clean(filepath.Join(root, s)))
		if err != nil {
			return "", false, fmt.Errorf("the pin site %s of %s: %v", s, workflow, err)
		}
		n := len(pins)
		for i, l := range strings.Split(string(text), "\n") {
			for _, re := range pinRE {
				if m := re.FindStringSubmatch(l); m != nil {
					pins = append(pins, pinAt{fmt.Sprintf("%s:%d", s, i+1), m[1]})
				}
			}
		}
		switch k := len(pins) - n; {
		case k == 0:
			bad = append(bad, s+" has no pin line the workflow writes")
		case k > 1:
			bad = append(bad, fmt.Sprintf("%s has %d pin lines; the workflow writes one", s, k))
		}
	}
	var b strings.Builder
	split := func() (string, bool, error) {
		fmt.Fprintf(&b, "sovereign-ops-pin: REFUSED: the %d pin sites of %s do not all name one image\n", len(sites), workflow)
		for _, p := range pins {
			fmt.Fprintf(&b, "  %s pins %s\n", p.at, p.tag)
		}
		for _, s := range bad {
			fmt.Fprintf(&b, "  %s\n", s)
		}
		return b.String(), true, nil
	}
	if len(bad) > 0 {
		return split()
	}
	// One image is one commit: a short and a long hash of one commit name the same image.
	commit := map[string]string{}
	commits := map[string]bool{}
	for _, p := range pins {
		if _, ok := commit[p.tag]; ok {
			continue
		}
		c, err := git(root, "rev-parse", "--verify", "--quiet", p.tag+"^{commit}")
		if err != nil {
			return "", false, fmt.Errorf("the pin %s at %s is no commit of this checkout's history (the cut fetches the whole history): %v", p.tag, p.at, err)
		}
		commit[p.tag] = c
		commits[c] = true
	}
	if len(commits) != 1 {
		return split()
	}
	pinned := commit[pins[0].tag]
	about, err := git(root, "-c", "log.showSignature=false", "log", "-1", "--format=%cs %s", pinned)
	if err != nil {
		return "", false, err
	}
	from, err := git(root, "rev-parse", "--verify", "--quiet", base+"^{commit}")
	if err != nil {
		return "", false, fmt.Errorf("the base %s, the commit the cut starts from, is no commit of this checkout: %v", base, err)
	}
	in, err := isAncestor(root, pinned, from)
	if err != nil {
		return "", false, err
	}
	if !in {
		fmt.Fprintf(&b, "sovereign-ops-pin: REFUSED: the pinned commit %s (%s) is not in the history of %s, the commit the cut starts from: the image was built from code the cut does not hold\n", pinned[:12], about, from[:12])
		sitesOf(&b, pins)
		return b.String(), true, nil
	}

	// The cut's own commit is not judged (from is its parent), and the files a cut writes on a
	// push path are not judged either: an earlier cut's commit on main ages no image.
	specs := pathspecs(paths)
	for _, p := range releaseOwned {
		specs = append(specs, ":(exclude,literal)"+p)
	}
	newest, err := git(root, append([]string{"-c", "log.showSignature=false", "log", "-1", "--format=%H", from, "--"}, specs...)...)
	if err != nil {
		return "", false, err
	}
	if newest == "" {
		return "", false, fmt.Errorf("no commit in the history of %s changes a push path of %s: its paths match nothing", from[:12], workflow)
	}
	after, err := git(root, append([]string{"-c", "log.showSignature=false", "log", "--format=%H %cs %s", pinned + ".." + from, "--"}, specs...)...)
	if err != nil {
		return "", false, err
	}
	if after != "" {
		later := strings.Split(after, "\n")
		first := strings.SplitN(later[0], " ", 2)
		fmt.Fprintf(&b, "sovereign-ops-pin: REFUSED: the hand-over tool image is older than the code the cut ships\n")
		fmt.Fprintf(&b, "  the pinned commit: %s %s\n", pinned[:12], about)
		fmt.Fprintf(&b, "  the newest commit on the push paths of %s in the history of %s, the commit the cut starts from: %s %s\n", workflow, from[:12], first[0][:12], first[len(first)-1])
		fmt.Fprintf(&b, "  it is not the pinned commit nor an ancestor of it; %d commit(s) on those paths came after the pin\n", len(later))
		sitesOf(&b, pins)
		fmt.Fprintf(&b, "  run %s on main (a push of a commit marked [skip ci] starts no build: then start it by workflow_dispatch); it builds the image and pins it at every site; then cut\n", workflow)
		return b.String(), true, nil
	}
	fmt.Fprintf(&b, "sovereign-ops-pin: holds: the %d pin sites name %s (%s), and the newest commit on the push paths of %s in the history of %s, the commit the cut starts from, is %s: the pinned commit or an ancestor of it\n", len(sites), pinned[:12], about, workflow, from[:12], newest[:12])
	return b.String(), false, nil
}

func sitesOf(b *strings.Builder, pins []pinAt) {
	fmt.Fprintf(b, "  the sites that pin %s:\n", pins[0].tag)
	for _, p := range pins {
		fmt.Fprintf(b, "    %s\n", p.at)
	}
}

// pushPaths are the items of on.push.paths, the paths whose change runs the build on main.
func pushPaths(lines []string) []string {
	on, push, paths := -1, -1, -1
	var out []string
	for _, l := range lines {
		t := strings.TrimSpace(l)
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		in := indent(l)
		if paths >= 0 {
			if in <= paths {
				return out
			}
			if strings.HasPrefix(t, "- ") {
				out = append(out, item(t[2:]))
			}
			continue
		}
		switch {
		case in == 0:
			if on >= 0 {
				return out
			}
			if t == "on:" || t == `"on":` || t == "'on':" {
				on = 0
			}
		case on < 0:
		case push < 0:
			if t == "push:" {
				push = in
			}
		case in <= push:
			return out
		case t == "paths:":
			paths = in
		}
	}
	return out
}

// pinSites are the paths of the one step that pushes the pin with the deploy-bump action.
func pinSites(lines []string) ([]string, error) {
	var sites []string
	steps := 0
	for i, l := range lines {
		t := strings.TrimSpace(l)
		if strings.TrimSpace(strings.TrimPrefix(t, "- ")) != deployBump {
			continue
		}
		steps++
		u := indent(l)
		if strings.HasPrefix(t, "- ") {
			u += 2
		}
		for j := i + 1; j < len(lines); j++ {
			s := strings.TrimSpace(lines[j])
			if s == "" || strings.HasPrefix(s, "#") {
				continue
			}
			if indent(lines[j]) < u {
				break
			}
			if !strings.HasPrefix(s, "paths:") {
				continue
			}
			if v := strings.TrimSpace(strings.TrimPrefix(s, "paths:")); v != "" && v[0] != '|' && v[0] != '>' {
				sites = append(sites, strings.Fields(item(v))...)
				break
			}
			for k := j + 1; k < len(lines); k++ {
				v := strings.TrimSpace(lines[k])
				if v != "" && indent(lines[k]) <= indent(lines[j]) {
					break
				}
				if !strings.HasPrefix(v, "#") {
					sites = append(sites, strings.Fields(v)...)
				}
			}
			break
		}
	}
	if steps != 1 {
		return nil, fmt.Errorf("%d steps use the deploy-bump action; one step pushes the pin", steps)
	}
	if len(sites) == 0 {
		return nil, errors.New("the step that pushes the pin names no paths")
	}
	return sites, nil
}

// pathspecs turn GitHub's path filters into Git's: `**` matches across folders in both.
func pathspecs(paths []string) []string {
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		if strings.HasPrefix(p, "!") {
			out = append(out, ":(exclude,glob)"+p[1:])
			continue
		}
		out = append(out, ":(glob)"+p)
	}
	return out
}

// item is a YAML scalar without its quotes or a trailing comment.
func item(t string) string {
	t = strings.TrimSpace(t)
	if t != "" && (t[0] == '\'' || t[0] == '"') {
		if j := strings.IndexByte(t[1:], t[0]); j >= 0 {
			return t[1 : j+1]
		}
	}
	if j := strings.Index(t, " #"); j >= 0 {
		t = t[:j]
	}
	return strings.TrimSpace(t)
}

func indent(l string) int { return len(l) - len(strings.TrimLeft(l, " ")) }

func git(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %v %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(string(out)), nil
}

// isAncestor: git merge-base --is-ancestor answers 0 for yes (also for the same commit), 1 for no.
func isAncestor(dir, a, b string) (bool, error) {
	cmd := exec.Command("git", "merge-base", "--is-ancestor", a, b)
	cmd.Dir = dir
	err := cmd.Run()
	var exit *exec.ExitError
	switch {
	case err == nil:
		return true, nil
	case errors.As(err, &exit) && exit.ExitCode() == 1:
		return false, nil
	}
	return false, fmt.Errorf("git merge-base --is-ancestor %s %s: %v", a, b, err)
}

func say(w io.Writer, format string, args ...any) { _, _ = fmt.Fprintf(w, format, args...) }
