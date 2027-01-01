package releasebuild

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"sigs.k8s.io/yaml"
)

// The cut of a candidate runs the whole build before its first publish, with
// --before-publish <charts>: the same steps, the same refusals, and a folder
// that is thrown away. The charts are the ones only this cut publishes, so no
// registry holds them yet. The build takes their files from the commit the cut
// packages them from, builds their dependencies as the cut does, and judges
// every image of them like that of any other chart. Their digest exists once
// they are published: that alone is not judged, and is named.

// cutChart is one chart the cut publishes.
type cutChart struct{ dir, commit string }

// parseCutCharts reads the lines `<name> <version> <chart folder> <commit>`
// that release-cut batch gives its guards in CUT_PUBLISHES. The key is
// "<name> <version>".
func parseCutCharts(text string) (map[string]cutChart, error) {
	out := map[string]cutChart{}
	for _, l := range strings.Split(text, "\n") {
		f := strings.Fields(l)
		if len(f) == 0 {
			continue
		}
		if len(f) != 4 || path.IsAbs(f[2]) || path.Clean(f[2]) != f[2] || strings.HasPrefix(f[2], "..") {
			return nil, fmt.Errorf("%q is not `<name> <version> <chart folder> <commit>`", l)
		}
		out[f[0]+" "+f[1]] = cutChart{dir: f[2], commit: f[3]}
	}
	return out, nil
}

func (j *chartJob) key() string { return path.Base(j.r.Repo) + " " + j.r.Tag }

// fetchCutChart writes the chart as the cut will package it into dst: its
// folder and its file:// dependencies at the commit, with the dependencies
// built. It returns the chart's folder.
func fetchCutChart(ctx context.Context, repo string, c cutChart, dst string) (string, error) {
	const depRepos, depBuild = "scripts/lib/helm-dep-repos.sh", "scripts/helm-dep.sh"
	want := []string{c.dir}
	take := func() error {
		_, _, err := extract(ctx, "git", repo, c.commit, dst, func(p string) bool {
			return p == depRepos || p == depBuild || underAny(p, want)
		})
		return err
	}
	if err := take(); err != nil {
		return "", err
	}
	dir := filepath.Join(dst, filepath.FromSlash(c.dir))
	raw, err := os.ReadFile(filepath.Join(dir, "Chart.yaml")) // #nosec G304 -- the chart just extracted
	if err != nil {
		return "", fmt.Errorf("the commit %s holds no chart in %s: %w", c.commit, c.dir, err)
	}
	var chart struct {
		Dependencies []struct{ Repository string }
	}
	if err := yaml.Unmarshal(raw, &chart); err != nil {
		return "", fmt.Errorf("%s/Chart.yaml: %w", c.dir, err)
	}
	if len(chart.Dependencies) == 0 {
		return dir, nil
	}
	for _, d := range chart.Dependencies {
		if rel, ok := strings.CutPrefix(d.Repository, "file://"); ok {
			want = append(want, path.Clean(path.Join(c.dir, rel)))
		}
	}
	if err := take(); err != nil {
		return "", err
	}
	// The one entry point of a dependency build, called as the publish of the cut calls it.
	_, err = run(ctx, "bash", "-c", `cd "$1" && . `+depRepos+` && add_dep_repos "$2" && sh `+depBuild+` build "$2"`, "release-build", dst, c.dir)
	return dir, err
}

// judgeOnly runs the whole build into a folder that is removed.
func judgeOnly(ctx context.Context, in input, d deps) ([]string, error) {
	out, err := os.MkdirTemp("", "release-build-judged-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(out) }()
	in.out = out
	lines, err := build(ctx, in, d)
	if err != nil {
		return nil, errors.New("the release of this commit cannot be built: " + err.Error())
	}
	return lines, nil
}

// notJudged names each chart the cut publishes: one the release holds, whose
// digest exists after the publish only, and one the release does not take.
func notJudged(publishes map[string]cutChart, jobs map[string]*chartJob) []string {
	taken := map[string]bool{}
	for _, j := range jobs {
		taken[j.key()] = true
	}
	var out []string
	for key := range publishes {
		if taken[key] {
			out = append(out, "not judged here: the digest of the chart "+key+", which only this cut publishes (its files and images are judged)")
		} else {
			out = append(out, "not judged here: the chart "+key+", which this cut publishes and no slot and no built Blueprint of the commit names, so the release does not hold it")
		}
	}
	sort.Strings(out)
	return out
}
