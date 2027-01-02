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

	"sigs.k8s.io/yaml"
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

// TestBuildRefusesAnImageOfOnePlatform: every image of a chart that a slot
// installs, of a DaemonSet and of a Deployment, is built for both platforms,
// else the build fails, names the image, where it was read and what it lacks,
// and writes no release.yaml. The images of a Blueprint no slot installs are
// not asked.
func TestBuildRefusesAnImageOfOnePlatform(t *testing.T) {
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
		head  = "images of the kit do not run on every machine, which may be linux/amd64 or linux/arm64:\n"
		where = "  clusters/_template/bootstrap-kit/02-bp-beta.yaml (HelmRelease bp-beta) rendered with value set 1: "
		place = "ghcr.io/openova-io/openova/node-place:1"
		agent = "quay.io/fixture/agent:2"
		// An image of a Deployment alone.
		deployed = "quay.io/fixture/standby:4.5"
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
		{"one cannot be read", map[string][]string{agent: {"error"}}, "1 " + head + where + "the platforms of " + agent + ": the registry said no"},
		{"a Deployment's cannot be read", map[string][]string{deployed: {"error"}}, ""},
		{"a Deployment's lacks arm64", map[string][]string{deployed: {"linux/amd64"}},
			"1 " + head + strings.NewReplacer("02-bp-beta", "01-bp-alpha", "bp-beta", "bp-alpha", "set 1", "set 2").Replace(where) + deployed + " lacks linux/arm64"},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := testDeps(reg, charts)
			d.platforms = func(_ context.Context, r ref, digest string) ([]string, error) {
				if strings.HasPrefix(r.Repo, tofuOriginPath) {
					return both, nil
				}
				if strings.HasSuffix(r.Repo, "of-a-blueprint") {
					t.Errorf("%s was asked: no slot installs it", r)
				}
				if digest == "" || digest != reg[r.String()] {
					t.Errorf("%s was asked by the digest %s", r, digest)
				}
				got, ok := c.has[r.String()]
				if !ok {
					return both, nil
				}
				if slices.Contains(got, "error") {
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

// An image of onePlatform passes and is named with its reason and its row, also
// when its platforms cannot be read; once it is built for both the note says
// that the entry can go. A DaemonSet's image is never excused. An image that
// cannot be resolved is left to resolveAll, which names it, and one without a
// digest is not published yet. An image that cannot be read is a note, and a
// DaemonSet's a fault. Each image is read once.
func TestJudgePlatformsExcusesWhatIsNamed(t *testing.T) {
	old := onePlatform
	t.Cleanup(func() { onePlatform = old })
	onePlatform = map[string]exception{"quay.io/x/listed": {"its authors say so", "AAA-1"}}
	amd, both := []string{"linux/amd64"}, nodePlatforms
	listed, other := found{value: "quay.io/x/listed:1", where: "a"}, found{value: "quay.io/x/other:1", where: "b"}
	for _, c := range []struct {
		name               string
		onNodes, installed []found
		has                []string
		err                error
		want               platformFaults
	}{
		{"listed", nil, []found{listed, listed}, amd, nil,
			platformFaults{notes: []string{"not built for linux/amd64 and linux/arm64: quay.io/x/listed:1: its authors say so (AAA-1)"}}},
		{"listed and not read", nil, []found{listed}, nil, errors.New("no"),
			platformFaults{notes: []string{"not built for linux/amd64 and linux/arm64: quay.io/x/listed:1: its authors say so (AAA-1)"}}},
		{"listed and built for both", nil, []found{listed}, both, nil,
			platformFaults{notes: []string{"built for linux/amd64 and linux/arm64: quay.io/x/listed:1: take its entry (AAA-1) out of onePlatform"}}},
		{"listed and on every node", []found{listed}, []found{listed}, amd, nil, platformFaults{lacking: []string{"a: quay.io/x/listed:1 lacks linux/arm64"}}},
		{"not listed", nil, []found{other}, amd, nil, platformFaults{lacking: []string{"b: quay.io/x/other:1 lacks linux/arm64"}}},
		{"not listed and not read", nil, []found{other}, nil, errors.New("quay.io/x/other:1: no"),
			platformFaults{notes: []string{"not known to be built for linux/amd64 and linux/arm64: b: the platforms of quay.io/x/other:1: no"}}},
		{"on every node and not read", []found{other}, []found{other}, nil, errors.New("quay.io/x/other:1: no"),
			platformFaults{unread: []string{"b: the platforms of quay.io/x/other:1: no"}}},
		{"listed, on every node and not read", []found{listed}, nil, nil, errors.New("quay.io/x/listed:1: no"),
			platformFaults{unread: []string{"a: the platforms of quay.io/x/listed:1: no"}}},
		{"both", []found{other}, []found{other}, both, nil, platformFaults{}},
		{"not held, not built yet", []found{{value: "quay.io/x/gone:1"}}, []found{{value: "quay.io/x/later:1"}}, amd, nil, platformFaults{}},
		{"none", nil, nil, amd, nil, platformFaults{}},
	} {
		reads := map[string]int{}
		d := deps{
			resolve: func(_ context.Context, r ref) (string, error) {
				if r.Repo == "x/gone" {
					return "", errors.New("not held")
				}
				if r.Repo == "x/later" {
					return "", nil
				}
				return dg("1"), nil
			},
			platforms: func(_ context.Context, r ref, _ string) ([]string, error) {
				reads[r.String()]++
				return c.has, c.err
			},
		}
		if got := judgePlatforms(t.Context(), d, mapper{}, c.onNodes, c.installed); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
		for image, n := range reads {
			if n != 1 {
				t.Errorf("%s: %s was read %d times", c.name, image, n)
			}
		}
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

// TestTheEntriesOfOnePlatformHaveAReasonAndARow: every entry says why its image
// lacks a platform and names a row of the plan.
func TestTheEntriesOfOnePlatformHaveAReasonAndARow(t *testing.T) {
	plan := string(readFile(filepath.Join(realTree, "docs", "ledger", "plan.yaml")))
	for name, e := range onePlatform {
		if r, err := parseRef(name + ":1"); err != nil || r.Host+"/"+r.Repo != name || strings.TrimSpace(e.reason) == "" ||
			!strings.Contains(plan, "\n- id: "+e.row+"\n") {
			t.Errorf("%q: %+v: an entry is a repository at its origin with a reason and a row of docs/ledger/plan.yaml", name, e)
		}
	}
}

// The edge filter comes from an image that is built for both platforms: no
// DaemonSet of bp-cilium runs the one its authors publish for linux/amd64.
func TestTheFilterComesFromAnImageOfThisRepository(t *testing.T) {
	j, d := ciliumJob(t)
	if _, err := chartImages(t.Context(), d, j, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	places := false
	for _, f := range j.onNodes {
		places = places || strings.Contains(f.value, "/openova-io/openova/sovereign-ops:")
		if strings.Contains(f.value, "coraza-proxy-wasm") {
			t.Errorf("a DaemonSet of bp-cilium runs %s, which is built for linux/amd64 alone", f.value)
		}
	}
	if !places {
		t.Errorf("no DaemonSet of bp-cilium runs the image that places the filter: %+v", j.onNodes)
	}
	// The image carries the version and the sum that the chart asks for. The
	// chart's own test (tests/coraza-filter.sh) compares them for a change of
	// the chart, this one for a change of the image.
	var v struct {
		CatalystOverlay struct {
			CorazaFilter struct{ Version, SHA256 string }
		}
	}
	if err := yaml.Unmarshal(readFile(filepath.Join(realTree, "platform", "cilium", "chart", "values.yaml")), &v); err != nil {
		t.Fatal(err)
	}
	want, image := v.CatalystOverlay.CorazaFilter, string(readFile(filepath.Join(realTree, "core", "cmd", "sovereign-ops", "Containerfile")))
	for _, line := range []string{"ARG CORAZA_FILTER_VERSION=" + want.Version, "ARG CORAZA_FILTER_SHA256=" + want.SHA256,
		"COPY --from=coraza /out/ /usr/local/share/coraza/", `f="coraza-proxy-wasm-${CORAZA_FILTER_VERSION}"`, `"/out/${f}.wasm"`} {
		if !strings.Contains(image, line) {
			t.Errorf("the Containerfile of sovereign-ops has no line %q, which bp-cilium asks for", line)
		}
	}
}
