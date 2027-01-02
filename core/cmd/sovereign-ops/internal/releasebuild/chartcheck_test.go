package releasebuild

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// checkFixture runs release-chart over a copy of the fixture chart that edit
// changed, in a copy of the fixture tree. The registry holds no chart: a pull
// request's chart is published after its merge only.
func checkFixture(t *testing.T, chart string, edit func(tree, dir string)) (string, error) {
	t.Helper()
	return checkFixtureOn(t, chart, edit, func(ref) ([]string, error) { return nodePlatforms, nil })
}

// checkFixtureOn is checkFixture with the platforms the registry tells.
func checkFixtureOn(t *testing.T, chart string, edit func(tree, dir string), platforms func(ref) ([]string, error)) (string, error) {
	t.Helper()
	tree := fixtureTree(t)
	dir := filepath.Join(t.TempDir(), "chart")
	if err := copyTree(filepath.Join(fixture, "charts", chart), dir, ""); err != nil {
		t.Fatal(err)
	}
	if edit != nil {
		edit(tree, dir)
	}
	reg := registry()
	for k := range reg {
		if strings.Contains(k, "/bp-") {
			delete(reg, k)
		}
	}
	d := testDeps(reg, "")
	d.fetch = nil
	d.platforms = func(_ context.Context, r ref, _ string) ([]string, error) { return platforms(r) }
	ev, err := chartCheck(t.Context(), []string{"--tree", tree, "--chart", dir}, io.Discard, d)
	return strings.Join(ev, "\n"), err
}

// change replaces old by new in a file and fails when old is not there.
func change(t *testing.T, file, old, text string) {
	t.Helper()
	b := readFile(file)
	if !strings.Contains(string(b), old) {
		t.Fatalf("%s holds no %q", file, old)
	}
	if err := os.WriteFile(file, []byte(strings.Replace(string(b), old, text, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestChartCheckPassesAChartTheReleaseTakes(t *testing.T) {
	for chart, want := range map[string]string{
		// The standby image is rendered by the secondary role's values alone.
		"bp-alpha-1.0.0": "bp-alpha: rendered with the values of 1 slot(s), 2 image(s)",
		"bp-gamma-0.3.0": "bp-gamma: rendered with its defaults, 1 image(s)",
	} {
		got, err := checkFixture(t, chart, nil)
		if err != nil || !strings.HasPrefix(got, want) {
			t.Errorf("%s: %q, %v; want %q", chart, got, err, want)
		}
	}
}

func TestChartCheckNamesWhatTheReleaseCannotTake(t *testing.T) {
	for _, c := range []struct{ name, chart, file, old, text, want string }{
		{"an image no registry holds, rendered with the values of one role only", "bp-alpha-1.0.0", "templates/deployment.yaml",
			"quay.io/fixture/standby:4.5", "quay.io/fixture/standby:4.6", "quay.io/fixture/standby:4.6: the registry answered 404"},
		{"a render that fails with the slot's values", "bp-alpha-1.0.0", "templates/deployment.yaml",
			"apiVersion", "{{ fail \"refused by the chart\" }}\napiVersion", "refused by the chart"},
		{"an image of a registry the environment has no path for", "bp-alpha-1.0.0", "templates/deployment.yaml",
			"quay.io/fixture/standby:4.5", "registry.example/fixture/standby:4.5", "registry.example"},
		{"a Blueprint no slot installs", "bp-gamma-0.3.0", "templates/deployment.yaml",
			"ghcr.io/fixture/gamma:", "ghcr.io/fixture/gone:", "ghcr.io/fixture/gone:"},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err := checkFixture(t, c.chart, func(_, dir string) { change(t, filepath.Join(dir, c.file), c.old, c.text) })
			if err == nil || !strings.Contains(err.Error(), "the release cannot take the chart") || !strings.Contains(err.Error(), c.want) {
				t.Errorf("got %v, want %q", err, c.want)
			}
		})
	}
}

// An image of one platform alone is refused in the change that brings it, when a
// slot installs the chart; platforms the registry does not tell are named only.
func TestChartCheckRefusesAnImageOfOnePlatform(t *testing.T) {
	amd := func(ref) ([]string, error) { return []string{"linux/amd64"}, nil }
	_, err := checkFixtureOn(t, "bp-alpha-1.0.0", nil, amd)
	if err == nil || !strings.Contains(err.Error(), "quay.io/fixture/standby:4.5 lacks linux/arm64") {
		t.Errorf("a slot's chart: %v", err)
	}
	if _, err := checkFixtureOn(t, "bp-gamma-0.3.0", nil, amd); err != nil {
		t.Errorf("a Blueprint no slot installs: %v", err)
	}
	got, err := checkFixtureOn(t, "bp-alpha-1.0.0", nil, func(r ref) ([]string, error) { return nil, fmt.Errorf("%s: too many requests", r) })
	if err != nil || !strings.Contains(got, "the platforms of quay.io/fixture/standby:4.5: too many requests") {
		t.Errorf("not told: %q, %v", got, err)
	}
}

// A raised version is judged against the slot's values too: the cut writes the
// slot's pin.
func TestChartCheckMatchesTheSlotByNameNotByVersion(t *testing.T) {
	got, err := checkFixture(t, "bp-alpha-1.0.0", func(_, dir string) {
		change(t, filepath.Join(dir, "Chart.yaml"), "version: 1.0.0", "version: 1.0.1")
	})
	if err != nil || !strings.Contains(got, "1 slot(s)") {
		t.Errorf("%q, %v", got, err)
	}
}

func TestChartCheckLeavesAChartTheReleaseDoesNotHold(t *testing.T) {
	for name, edit := range map[string]func(tree, dir string){
		"no slot and no Blueprint": func(_, dir string) { change(t, filepath.Join(dir, "Chart.yaml"), "name: bp-gamma", "name: bp-other") },
		"its image is not built": func(tree, _ string) {
			change(t, filepath.Join(tree, "platform/gamma/blueprint.yaml"), "  name: bp-gamma\nspec:\n",
				"  name: bp-gamma\n  annotations:\n    "+imageState+": "+notBuilt+"\nspec:\n  visibility: unlisted\n")
		},
	} {
		got, err := checkFixture(t, "bp-gamma-0.3.0", edit)
		if err != nil || !strings.Contains(got, "the release does not hold it") {
			t.Errorf("%s: %q, %v", name, got, err)
		}
	}
}

func TestChartCheckUsage(t *testing.T) {
	for _, args := range [][]string{nil, {"--tree", "x"}, {"--chart", "x"}, {"--tree", "x", "--chart", "y", "z"},
		{"--tree", "x", "--chart", "y", "--base", "HEAD"}, {"--tree", "x", "--chart", "y", "--base", "", "--builds", "z"}} {
		if _, err := chartCheck(t.Context(), args, io.Discard, deps{}); err == nil || err.Error() != chartUsage {
			t.Errorf("%v: %v", args, err)
		}
	}
}

// The pull request check runs the command over the chart of each job, after
// the pending image pins and the chart's dependencies are in the tree. For a
// pull request alone it gives the base, which its checkout holds.
func TestThePullRequestCheckRunsTheBuilder(t *testing.T) {
	text := string(readFile("../../../../../.github/workflows/chart-tests-pr.yaml"))
	last := -1
	for _, want := range []string{
		`(?m)^  chart-tests:$`,
		`fetch-depth: 2`,
		`pending-pins -repo "\$GITHUB_WORKSPACE"`,
		`scripts/helm-dep\.sh build "\$chart_dir"`,
		`docker login ghcr\.io`,
		`(?m)^ +raised=\(\)\n +if \[ "\$\{\{ github\.event_name \}\}" = pull_request \]; then\n +\(cd \S+ && go run \./cmd/published-pins --images > "\$RUNNER_TEMP/builds"\)\n +\(cd \S+ && go run \./cmd/model-images list\) \| awk [^\n]+\{print \$2 "@" \$4,\n +"\.github/workflows/mirror-model-images\.yaml", "tools/guards/cmd/model-images/models\.json"\}' >> "\$RUNNER_TEMP/builds"\n +raised=\(--base 'HEAD\^1' --builds "\$RUNNER_TEMP/builds"\)\n +fi$`,
		`sovereign-ops" release-chart --tree "\$GITHUB_WORKSPACE" --chart "\$\{\{ matrix\.path \}\}/chart" "\$\{raised\[@\]\}"`,
	} {
		at := regexp.MustCompile(want).FindStringIndex(text)
		if at == nil || at[0] < last {
			t.Fatalf("chart-tests-pr.yaml: %s is missing or out of order", want)
		}
		last = at[0]
	}
}
