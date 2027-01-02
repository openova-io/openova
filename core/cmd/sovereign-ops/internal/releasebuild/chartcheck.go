package releasebuild

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/release"
)

const chartUsage = "usage: release-chart --tree <folder> --chart <chart folder> [--values <file>[+<file>]] (repeatable) [--base <commit> --builds <file>]"

// ChartCheck runs release-chart: it judges one chart folder of a source tree
// as release-build will judge the chart once it is published. It renders the
// folder with the values of every slot that installs the chart (a Blueprint no
// slot installs: with its defaults) and resolves every image of the renders
// and of its Chart.yaml. The chart itself is asked from no registry: a pull
// request's chart is published after its merge only. Its dependencies must be
// in charts/ (scripts/helm-dep.sh build).
//
// An image of a chart that a slot installs runs on every machine of
// nodePlatforms, as release-build judges it. Platforms that the registry does
// not tell are named and pass here: release-build alone stops on them, for an
// image of a DaemonSet.
//
// An image no registry holds is a problem, as it is for release-build. With
// --base, which the check of a pull request alone gives, an image that the
// change since that commit raises to a new version and that a workflow of the
// tree builds after the merge is named and passes (raised.go).
func ChartCheck(ctx context.Context, args []string, stderr io.Writer) ([]string, error) {
	return chartCheck(ctx, args, stderr, deps{resolve: newResolver().Resolve, render: helmTemplate("helm"), platforms: readPlatforms()})
}

func chartCheck(ctx context.Context, args []string, stderr io.Writer, d deps) ([]string, error) {
	fs := flag.NewFlagSet("release-chart", flag.ContinueOnError)
	fs.SetOutput(stderr)
	tree := fs.String("tree", "", "the source tree: clusters/_template, the value sets and the Blueprints (required)")
	dir := fs.String("chart", "", "the folder of the chart, with its dependencies built (required)")
	var sets multiFlag
	fs.Var(&sets, "values", "a value set: files of the tree joined by + (repeatable; default the sets of release-build)")
	base := fs.String("base", "", "the commit a pull request is judged against: an image the change raises passes when it is built after the merge (with --builds)")
	builds := fs.String("builds", "", "the images the workflows of the tree build: the output of published-pins --images, and <image>@<digest> lines for images whose digest the tree states (with --base)")
	if err := fs.Parse(args); err != nil || *tree == "" || *dir == "" || (*base == "") != (*builds == "") || fs.NArg() != 0 {
		return nil, errors.New(chartUsage)
	}
	if len(sets) == 0 {
		sets = defaultValueSets
	}
	raw, err := os.ReadFile(filepath.Join(*dir, "Chart.yaml")) // #nosec G304 -- the chart the caller names
	if err != nil {
		return nil, err
	}
	var chart struct{ Name, Version string }
	if err := yaml.Unmarshal(raw, &chart); err != nil {
		return nil, fmt.Errorf("%s: %w", *dir, err)
	}
	if chart.Name == "" || chart.Version == "" {
		return nil, fmt.Errorf("%s: its Chart.yaml has no name or no version", *dir)
	}
	vars, err := readValueSets(*tree, sets)
	if err != nil {
		return nil, err
	}
	if d.kube, err = setK3s(*tree, vars); err != nil {
		return nil, err
	}
	m, err := newMapper(vars[0]["REGISTRY_PROXY_PROJECTS_JSON"])
	if err != nil {
		return nil, err
	}
	j, problems, err := jobOf(*tree, chart.Name, vars)
	if err != nil {
		return nil, err
	}
	var raised raise
	if *base != "" {
		if raised, err = newRaise(ctx, *tree, *dir, *base, *builds); err != nil {
			return nil, err
		}
		d.resolve = raised.resolve(d.resolve)
	}
	var images []found
	if j != nil {
		j.r.Tag, j.r.Digest = chart.Version, ""
		work, err := os.MkdirTemp("", "release-chart-")
		if err != nil {
			return nil, err
		}
		defer func() { _ = os.RemoveAll(work) }()
		d.fetch = func(context.Context, ref, string) (string, error) { return *dir, nil }
		if images, err = chartImages(ctx, d, j, work); err != nil {
			problems = append(problems, err.Error())
		}
	}
	arts, problems := resolveAll(ctx, d, m, images, m.path, release.KindImage, nil, problems)
	var judged platformFaults
	if j != nil && len(j.slots) > 0 {
		judged = judgePlatforms(ctx, d, m, j.onNodes, images)
		problems = append(problems, judged.lacking...)
	}
	if len(problems) > 0 {
		sort.Strings(problems)
		return nil, fmt.Errorf("the release cannot take the chart %s, %d problems:\n  %s", chart.Name, len(problems), strings.Join(problems, "\n  "))
	}
	if j == nil {
		return []string{chart.Name + ": no slot installs it and no built Blueprint names it, so the release does not hold it"}, nil
	}
	how := fmt.Sprintf("the values of %d slot(s)", len(j.slots))
	if len(j.slots) == 0 {
		how = "its defaults"
	}
	return append([]string{fmt.Sprintf("%s: rendered with %s, %d image(s), each with a digest at its registry", chart.Name, how, len(arts)-len(raised.later))}, slices.Concat(raised.later, judged.notes, judged.unread)...), nil
}

// jobOf returns the job release-build makes of the chart name: every slot that
// installs it, else the Blueprint that names it, else nil. The cut writes one
// version into the slots and the Blueprint, so the versions of the tree do not
// part them. A problem of the kit is returned whatever slot has it: a slot the
// builder cannot read may be the chart's own.
func jobOf(tree, name string, vars []map[string]string) (*chartJob, []string, error) {
	kit, err := readKit(tree, vars)
	if err != nil {
		return nil, nil, err
	}
	bps, err := blueprintCharts(tree, vars[0]["REGISTRY_HOST"], vars[0]["REGISTRY_PATH_CHARTS"])
	if err != nil {
		return nil, nil, err
	}
	if bps, err = withoutUnbuilt(tree, bps, kit.slots); err != nil {
		return nil, nil, err
	}
	problems := append([]string(nil), kit.problems...)
	var j *chartJob
	for _, s := range kit.slots {
		if path.Base(s.chart.Repo) != name {
			continue
		}
		if j == nil {
			j = &chartJob{r: s.chart, where: s.where}
		}
		j.slots = append(j.slots, s)
	}
	for _, f := range bps {
		r, err := parseRef(f.value)
		if err != nil {
			problems = append(problems, f.where+": "+err.Error())
		} else if j == nil && path.Base(r.Repo) == name {
			j = &chartJob{r: r, where: f.where}
		}
	}
	return j, problems, nil
}
