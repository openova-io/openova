package releasebuild

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// cutRepo is the fixture with the sources of bp-gamma, which only the running
// cut publishes: the chart names image, and a helper of its file:// dependency
// renders it. It returns the checkout and the commit.
func cutRepo(t *testing.T, image string) (string, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "src")
	if err := copyTree(fixture, dir, "charts"); err != nil {
		t.Fatal(err)
	}
	for p, text := range map[string]string{
		"platform/gamma/chart/Chart.yaml": "apiVersion: v2\nname: bp-gamma\nversion: 0.3.0\n" +
			"dependencies:\n  - name: gamma-lib\n    version: 0.1.0\n    repository: file://../../gamma-lib\n",
		"platform/gamma/chart/values.yaml":      "tag: x\n",
		"platform/gamma/chart/templates/d.yaml": "{{ include \"gamma-lib.pod\" . }}\n",
		"platform/gamma-lib/Chart.yaml":         "apiVersion: v2\nname: gamma-lib\nversion: 0.1.0\ntype: library\n",
		"platform/gamma-lib/templates/_pod.tpl": "{{ define \"gamma-lib.pod\" }}\napiVersion: v1\nkind: Pod\nmetadata: {name: g}\nspec: {containers: [{name: g, image: \"" + image + "\"}]}\n{{ end }}\n",
		"scripts/helm-dep.sh":                   string(readFile("../../../../../scripts/helm-dep.sh")),
		"scripts/lib/helm-dep-repos.sh":         string(readFile("../../../../../scripts/lib/helm-dep-repos.sh")),
	} {
		file := filepath.Join(dir, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(file), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir, repoOf(t, dir)
}

// TestBeforePublishJudgesTheWholeRelease: the build a cut runs before its first
// publish judges a chart no registry holds yet by its files at the commit: an
// image that does not exist is named with its chart. The digest of that chart
// is said to be not judged. A chart that neither the registry holds nor the cut
// publishes is refused. Nothing is written.
func TestBeforePublishJudgesTheWholeRelease(t *testing.T) {
	const there, gone = "ghcr.io/fixture/gamma:0.3.0", "ghcr.io/fixture/gone:9"
	const gamma = "platform/gamma/blueprint.yaml rendered with its defaults: "
	for _, c := range []struct {
		name, image string
		publishes   func(sha string) string
		refused     string // what the error says; empty: the cut goes on
	}{
		{"every image exists", there, func(sha string) string {
			return "bp-gamma 0.3.0 platform/gamma/chart " + sha + "\nbp-extra 1.0.0 platform/extra/chart " + sha + "\n"
		}, ""},
		{"an image does not exist", gone, func(sha string) string { return "bp-gamma 0.3.0 platform/gamma/chart " + sha },
			"1 references cannot be resolved to a digest:\n  " + gamma + gone + ": "},
		{"a chart no cut publishes", there, func(string) string { return "" },
			"the chart ghcr.io/openova-io/bp-gamma:0.3.0: the registry answered 404 Not Found; this cut does not publish it"},
		{"a chart folder the commit lacks", there, func(sha string) string { return "bp-gamma 0.3.0 platform/none/chart " + sha },
			"holds no chart in platform/none/chart"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("TMPDIR", t.TempDir())
			repo, sha := cutRepo(t, c.image)
			reg := registry()
			delete(reg, "ghcr.io/openova-io/bp-gamma:0.3.0")
			lines, err := mainWith(context.Background(), []string{"--repo", repo, "--commit", sha, "--version", "0.0.0", "--before-publish", c.publishes(sha)},
				io.Discard, testDeps(reg, filepath.Join(fixture, "charts")))
			if left, _ := filepath.Glob(filepath.Join(os.TempDir(), "*release*")); len(left) != 0 {
				t.Errorf("the judgement left %q", left)
			}
			if c.refused != "" {
				if err == nil || !strings.Contains(err.Error(), c.refused) {
					t.Fatalf("got %v, want a refusal that says %q", err, c.refused)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			text := strings.Join(lines, "\n")
			for _, want := range []string{"release.yaml lists 15 artifacts: 2 chart, 7 image,", "nothing is written",
				"not judged here: the digest of the chart bp-gamma 0.3.0, which only this cut publishes",
				"not judged here: the chart bp-extra 1.0.0, which this cut publishes and no slot"} {
				if !strings.Contains(text, want) {
					t.Errorf("the output lacks %q:\n%s", want, text)
				}
			}
		})
	}
}

// TestBeforePublishReadsAChartAtItsOwnCommit: a chart is judged at the commit its
// line names, not at the commit the release is built from: an image that does not
// exist, named only in the later commit, refuses nothing.
func TestBeforePublishReadsAChartAtItsOwnCommit(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	repo, named := cutRepo(t, "ghcr.io/fixture/gamma:0.3.0")
	lib := filepath.Join(repo, "platform", "gamma-lib", "templates", "_pod.tpl")
	later := strings.Replace(string(readFile(lib)), "fixture/gamma:0.3.0", "fixture/gone:9", 1)
	if err := os.WriteFile(lib, []byte(later), 0o600); err != nil {
		t.Fatal(err)
	}
	head := repoOf(t, repo)
	if head == named {
		t.Fatal("the later commit was not made")
	}
	for _, c := range []struct{ name, at, refused string }{{"the named commit", named, ""}, {"the later commit", head, "ghcr.io/fixture/gone:9"}} {
		reg := registry()
		delete(reg, "ghcr.io/openova-io/bp-gamma:0.3.0")
		_, err := mainWith(context.Background(), []string{"--repo", repo, "--commit", head, "--version", "0.0.0", "--before-publish", "bp-gamma 0.3.0 platform/gamma/chart " + c.at},
			io.Discard, testDeps(reg, filepath.Join(fixture, "charts")))
		if c.refused == "" && err != nil || c.refused != "" && (err == nil || !strings.Contains(err.Error(), c.refused)) {
			t.Errorf("%s: got %v, want a refusal that says %q", c.name, err, c.refused)
		}
	}
}

// TestBeforePublishArguments: a line that is no chart of a cut, an output
// folder and a second mode are refused.
func TestBeforePublishArguments(t *testing.T) {
	for _, more := range [][]string{{"--before-publish", "bp-a 1.0.0 platform/a"}, {"--before-publish", "bp-a 1.0.0 ../a abc"},
		{"--before-publish", "", "--out", "x"}, {"--before-publish", "", "--kit-only"}, {"--before-publish", "", "--tofu-providers"}} {
		if _, err := mainWith(context.Background(), append([]string{"--commit", "abc", "--version", "1.0.0"}, more...), io.Discard, deps{}); err == nil || err.Error() != usage {
			t.Errorf("%v: %v", more, err)
		}
	}
}
