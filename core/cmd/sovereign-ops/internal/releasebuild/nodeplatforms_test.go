package releasebuild

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

const nodeAgent = `apiVersion: apps/v1
kind: DaemonSet
metadata:
  name: agent
spec:
  template:
    spec:
      initContainers:
        - name: place
          image: ghcr.io/openova-io/openova/node-place:1
      containers:
        - name: agent
          image: quay.io/fixture/agent:2
`

// The images of a DaemonSet are read, of its init containers and of a List
// too; those of what the scheduler places are not.
func TestNodeImages(t *testing.T) {
	text := nodeAgent + `---
apiVersion: apps/v1
kind: Deployment
spec: {template: {spec: {containers: [{image: one-node:1}]}}}
---
apiVersion: v1
kind: List
items:
  - kind: DaemonSet
    spec: {template: {spec: {containers: [{image: in-a-list:1}]}}}
  - kind: Service
    spec: {ports: [{port: 1}]}
`
	got, err := nodeImages([]byte(text))
	want := []string{"ghcr.io/openova-io/openova/node-place:1", "quay.io/fixture/agent:2", "in-a-list:1"}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("got %q %v, want %q", got, err, want)
	}
	if _, err := nodeImages([]byte("kind: DaemonSet\nspec: [")); err == nil {
		t.Error("a document that is no YAML was read")
	}
}

// TestBuildRefusesANodeImageOfOnePlatform: the DaemonSet of a chart that a
// slot installs runs images of both platforms, else the build fails, names the
// image, where it was read and what it lacks, and writes no release.yaml. The
// images of a Deployment and of a Blueprint no slot installs are not asked.
func TestBuildRefusesANodeImageOfOnePlatform(t *testing.T) {
	repo, sha := fixtureRepo(t)
	charts := filepath.Join(t.TempDir(), "charts")
	if err := copyTree(filepath.Join(fixture, "charts"), charts, ""); err != nil {
		t.Fatal(err)
	}
	for chart, text := range map[string]string{"bp-beta-2.0.0": nodeAgent, "bp-gamma-0.3.0": strings.ReplaceAll(nodeAgent, "fixture/agent:2", "fixture/of-a-blueprint:1")} {
		if err := os.WriteFile(filepath.Join(charts, chart, "templates", "daemonset.yaml"), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	reg := registry()
	reg["ghcr.io/openova-io/openova/node-place:1"] = dg("8")
	reg["quay.io/fixture/agent:2"] = dg("9")
	reg["quay.io/fixture/of-a-blueprint:1"] = dg("0")
	const (
		head  = "images of the DaemonSets would keep a node of the kit from Ready, which runs linux/amd64 or linux/arm64:\n"
		where = "  clusters/_template/bootstrap-kit/02-bp-beta.yaml (HelmRelease bp-beta) rendered with value set 1: "
		place = "ghcr.io/openova-io/openova/node-place:1"
		agent = "quay.io/fixture/agent:2"
	)
	both := []string{"linux/amd64", "linux/arm64", "unknown/unknown"}
	for _, c := range []struct {
		name string
		has  map[string][]string
		want string
	}{
		{"both have both", map[string][]string{place: both, agent: both}, ""},
		{"ours is no index", map[string][]string{place: nil, agent: both},
			"1 " + head + where + place + " is an image of one platform, not an index of linux/amd64 and linux/arm64"},
		{"ours lacks arm64", map[string][]string{place: {"linux/amd64"}, agent: both}, "1 " + head + where + place + " lacks linux/arm64"},
		{"both lack one", map[string][]string{place: {"linux/amd64"}, agent: {"linux/arm64", "linux/arm"}},
			"2 " + head + where + place + " lacks linux/arm64\n" + where + agent + " lacks linux/amd64"},
		{"one cannot be read", map[string][]string{place: both}, "1 " + head + where + "the platforms of " + agent + ": the registry said no"},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := testDeps(reg, charts)
			d.platforms = func(_ context.Context, r ref, digest string) ([]string, error) {
				if strings.HasPrefix(r.Repo, tofuOriginPath) {
					return both, nil
				}
				got, ok := c.has[r.String()]
				if digest != reg[r.String()] {
					t.Errorf("%s was asked by the digest %s", r, digest)
				}
				if !ok {
					return nil, errors.New(r.String() + ": the registry said no")
				}
				return got, nil
			}
			out := filepath.Join(t.TempDir(), "out")
			_, err := runBuild(t, repo, sha, out, d)
			said := ""
			if err != nil {
				said = err.Error()
			}
			if said != c.want {
				t.Fatalf("error:\n%s\nwant:\n%s", said, c.want)
			}
			if _, serr := os.Stat(filepath.Join(out, "release.yaml")); (serr == nil) != (c.want == "") {
				t.Errorf("release.yaml: %v", serr)
			}
		})
	}
}

// An image of onePlatform is asked nothing and named with its reason; one that
// cannot be resolved is left to resolveAll, which names it.
func TestJudgePlatformsLeavesWhatIsNamed(t *testing.T) {
	m := mapper{"ghcr.io": "proxy-ghcr"}
	d := deps{
		resolve: func(context.Context, ref) (string, error) { return "", errors.New("not held") },
		platforms: func(_ context.Context, r ref, _ string) ([]string, error) {
			t.Errorf("%s was asked", r)
			return nil, nil
		},
	}
	named := found{value: "ghcr.io/corazawaf/coraza-proxy-wasm@" + dg("1"), where: "a"}
	problems, notes := judgePlatforms(t.Context(), d, m, []found{named, named, {value: "quay.io/x/gone:1", where: "b"}})
	if len(problems) != 0 || len(notes) != 1 || !strings.Contains(notes[0], "coraza-proxy-wasm@"+dg("1")+": the project publishes linux/amd64 alone") {
		t.Errorf("problems %q, notes %q", problems, notes)
	}
}

// A DaemonSet of the kit's plain manifests is judged by the image it runs: the
// one an image override gives, when one names it.
func TestPlainNodeImagesFollowTheOverrides(t *testing.T) {
	k, err := readKit(writeTree(t, map[string]string{
		kitDir + "/bootstrap-kit/kustomization.yaml": "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\n" +
			"resources: [agent.yaml]\nimages:\n  - {name: quay.io/fixture/agent, newTag: \"3\"}\n",
		kitDir + "/bootstrap-kit/agent.yaml": nodeAgent,
	}), []map[string]string{{}})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, f := range k.onNodes {
		got = append(got, f.value)
	}
	want := []string{"ghcr.io/openova-io/openova/node-place:1", "quay.io/fixture/agent:3"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

// TestOnePlatformNamesWhatTheKitRuns: every entry names an image that a
// DaemonSet of the real kit runs, says why, and is no image of this repository.
func TestOnePlatformNamesWhatTheKitRuns(t *testing.T) {
	j, d := ciliumJob(t)
	if _, err := chartImages(t.Context(), d, j, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	m, err := newMapper(`{"docker.io":"proxy-dockerhub","ghcr.io":"proxy-ghcr","quay.io":"proxy-quay"}`)
	if err != nil {
		t.Fatal(err)
	}
	var run []string
	for _, f := range j.onNodes {
		r, err := parseRef(f.value)
		if err == nil {
			r, err = m.origin(r)
		}
		if err != nil {
			t.Fatal(err)
		}
		if name := r.Host + "/" + r.Repo; !slices.Contains(run, name) {
			run = append(run, name)
		}
	}
	if !slices.Contains(run, "ghcr.io/openova-io/openova/sovereign-ops") {
		t.Errorf("the DaemonSets of bp-cilium run %q: the image of this repository that places the filter is not read", run)
	}
	for name, why := range onePlatform {
		if strings.HasPrefix(name, "ghcr.io/openova-io/") || why == "" || !slices.Contains(run, name) {
			t.Errorf("%q (%q): an entry names an image of another project that a DaemonSet of bp-cilium runs, with its reason; they run %q", name, why, run)
		}
	}
}
