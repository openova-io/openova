package releasebuild

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/controllers/pkg/release"
)

// realKube is the Kubernetes version of this tree's release.
func realKube(t *testing.T) string {
	t.Helper()
	_, kube, err := readK3s(realTree)
	if err != nil {
		t.Fatal(err)
	}
	return kube
}

// TestTheReleaseIsBuiltForTheK3sOfItsNodes: a chart that brings another image
// from one Kubernetes version on, and one that names the k3s of the slot, have
// in the release the images of the version the tree's nodes get, and the release
// states that version. The value set of the tree says another one.
func TestTheReleaseIsBuiltForTheK3sOfItsNodes(t *testing.T) {
	charts := filepath.Join(t.TempDir(), "charts")
	if err := copyTree(filepath.Join(fixture, "charts"), charts, ""); err != nil {
		t.Fatal(err)
	}
	change(t, filepath.Join(charts, "bp-alpha-1.0.0", "templates", "deployment.yaml"), "      containers:\n", `      containers:
        - name: by-version
          image: quay.io/fixture/{{ if semverCompare ">=1.36.1" .Capabilities.KubeVersion.Version }}newer{{ else }}older{{ end }}:1.0
        - name: upgrade
          image: quay.io/fixture/upgrade:{{ .Values.k3s | replace "+" "-" }}
`)
	repo, sha := fixtureRepoWith(t, func(dir string) {
		change(t, filepath.Join(dir, filepath.FromSlash(nodeContentManifest)), "k3sVersion: v1.32.9+k3s1", "k3sVersion: v1.36.1+k3s2")
		change(t, filepath.Join(dir, kitDir, "bootstrap-kit", "01-bp-alpha.yaml"), "  values:\n", "  values:\n    k3s: \"${K3S_VERSION:=}\"\n")
	})
	reg := registry()
	for _, im := range []string{"newer:1.0", "older:1.0", "upgrade:v1.36.1-k3s2", "upgrade:v1.32.9-k3s1"} {
		reg["quay.io/fixture/"+im] = dg("e")
	}
	out := filepath.Join(t.TempDir(), "out")
	if _, err := runBuild(t, repo, sha, out, testDeps(reg, charts)); err != nil {
		t.Fatal(err)
	}
	r := readRelease(t, out)
	var got []string
	for _, a := range r.Artifacts {
		for _, name := range []string{"/newer", "/older", "/upgrade"} {
			if strings.HasSuffix(a.Path, "fixture"+name) {
				got = append(got, name+":"+strings.Join(a.Tags, ","))
			}
		}
	}
	if s := strings.Join(got, " "); s != "/newer:1.0 /upgrade:v1.36.1-k3s2" {
		t.Errorf("the release lists %q, want the images of Kubernetes v1.36.1 alone", s)
	}
	if want := (release.Kubernetes{Minimum: "v1.36.1", Maximum: "v1.36.99"}); r.Kubernetes != want {
		t.Errorf("the release states the Kubernetes %+v, want %+v", r.Kubernetes, want)
	}
}

// TestTheChartCheckRendersForTheK3sOfTheTree: release-chart judges a chart as
// the release will render it.
func TestTheChartCheckRendersForTheK3sOfTheTree(t *testing.T) {
	_, err := checkFixture(t, "bp-gamma-0.3.0", func(tree, dir string) {
		change(t, filepath.Join(tree, filepath.FromSlash(nodeContentManifest)), "k3sVersion: v1.32.9+k3s1", "k3sVersion: v1.36.1+k3s2")
		change(t, filepath.Join(dir, "templates", "deployment.yaml"), "apiVersion", "{{ fail (printf \"rendered for %s\" .Capabilities.KubeVersion.Version) }}\napiVersion")
	})
	if err == nil || !strings.Contains(err.Error(), "rendered for v1.36.1") {
		t.Errorf("the check of the chart: %v, want a render for v1.36.1", err)
	}
}

// TestNoRenderWithoutAKubernetesVersion: a tree that names no k3s builds no
// release, and helm is never started without a version.
func TestNoRenderWithoutAKubernetesVersion(t *testing.T) {
	for name, line := range map[string]string{"missing": "", "empty": "k3sVersion:\n", "no k3s release": "k3sVersion: v1.36.1\n", "a range": "k3sVersion: v1.36+k3s1\n"} {
		repo, sha := fixtureRepoWith(t, func(dir string) {
			change(t, filepath.Join(dir, filepath.FromSlash(nodeContentManifest)), "k3sVersion: v1.32.9+k3s1\n", line)
		})
		_, err := runBuild(t, repo, sha, filepath.Join(t.TempDir(), "out"), testDeps(registry(), filepath.Join(fixture, "charts")))
		if err == nil || !strings.Contains(err.Error(), nodeContentManifest+": k3sVersion must be a k3s release") {
			t.Errorf("%s: %v", name, err)
		}
	}
	tree := fixtureTree(t)
	if err := os.Remove(filepath.Join(tree, filepath.FromSlash(nodeContentManifest))); err != nil {
		t.Fatal(err)
	}
	if _, err := chartCheck(t.Context(), []string{"--tree", tree, "--chart", filepath.Join(fixture, "charts", "bp-gamma-0.3.0")}, io.Discard, testDeps(registry(), "")); err == nil || !strings.Contains(err.Error(), "the k3s version of a node") {
		t.Errorf("a tree without the manifest: %v", err)
	}
	if _, err := helmTemplate("no-such-program")(context.Background(), "", "a-chart", "r", "n", ""); err == nil || !strings.Contains(err.Error(), "names no Kubernetes version") {
		t.Errorf("a render without a version: %v", err)
	}
}
