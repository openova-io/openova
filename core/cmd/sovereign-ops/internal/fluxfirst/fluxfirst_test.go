package fluxfirst

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
)

// tree is the repository root, seen from this package.
const tree = "../../../../../"

const slot = `apiVersion: v1
kind: Namespace
metadata: {name: flux-system}
---
apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata: {name: bp-flux, namespace: flux-system}
spec:
  interval: 15m
  chart: {spec: {chart: bp-flux, version: 9.9.9}}
`

// cluster is an API server with the parts flux-first reads. Its engine is one
// rule: a bp-flux at the chart version 9.9.9 rolls the controllers to 2.8.8.
type cluster struct {
	mu        sync.Mutex
	tags      map[string]string // controller -> tag
	rolling   int               // polls until a rolled controller is available
	minor     string
	chart     string // of the running bp-flux, "" = there is none
	suspended bool
	reverts   int // how often the older kit writes its bp-flux back
	stuck     bool
	stored    map[string][]string // definition -> stored versions
	managed   string              // apiVersion of the one HelmRelease's field manager
	conflicts int
	writes    []string
}

func (c *cluster) roll(tag string) {
	source, helm := "v1.8.5", "v1.5.5"
	switch tag {
	case "2.8.1":
		source, helm = "v1.8.0", "v1.5.1"
	case "2.7.5":
		source, helm = "v1.7.4", "v1.4.5"
	case "2.6.4":
		source, helm = "v1.6.2", "v1.3.0"
	}
	c.tags = map[string]string{"source-controller": source, "kustomize-controller": source, "helm-controller": helm}
}

func (c *cluster) flux(ready bool) map[string]any {
	st := "False"
	if ready {
		st = "True"
	}
	return map[string]any{
		"metadata": map[string]any{"generation": 1},
		"spec": map[string]any{"suspend": c.suspended,
			"chart": map[string]any{"spec": map[string]any{"version": c.chart}}},
		"status": map[string]any{"observedGeneration": 1,
			"conditions": []any{map[string]any{"type": "Ready", "status": st, "reason": "R"}}},
	}
}

func (c *cluster) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	answer := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	const hrs = "/apis/helm.toolkit.fluxcd.io/v2/"
	path := r.URL.Path
	if r.Method == http.MethodPatch {
		body, _ := io.ReadAll(r.Body)
		if r.Header.Get("Content-Type") != merge || r.URL.Query().Get("fieldManager") != "flux-first" {
			http.Error(w, `{"message":"bad patch"}`, http.StatusUnsupportedMediaType)
			return
		}
		if strings.HasSuffix(path, "/helmreleases/app") && c.conflicts > 0 {
			c.conflicts--
			http.Error(w, `{"message":"conflict"}`, http.StatusConflict)
			return
		}
		c.writes = append(c.writes, path[strings.LastIndex(strings.TrimSuffix(path, "/status"), "/")+1:]+" "+string(body))
		switch {
		case path == bpFlux:
			c.chart = "9.9.9"
			if c.reverts > 0 {
				c.reverts--
				c.chart = "1.0.0"
			} else if !c.stuck {
				c.roll("2.8.8")
				c.rolling = 3
			}
		case strings.HasSuffix(path, "/status"):
			name := strings.TrimSuffix(strings.TrimPrefix(path, crds), "/status")
			c.stored[name] = []string{c.stored[name][len(c.stored[name])-1]}
		case strings.HasSuffix(path, "/helmreleases/app"):
			c.managed = "helm.toolkit.fluxcd.io/v2"
		}
		answer(map[string]any{})
		return
	}
	app := map[string]any{"metadata": map[string]any{"name": "app", "namespace": "a", "resourceVersion": "7",
		"managedFields": []any{map[string]any{"manager": "m", "apiVersion": c.managed}}}}
	switch {
	case path == "/version":
		answer(map[string]string{"major": "1", "minor": c.minor})
	case path == bpFlux && c.chart != "":
		answer(c.flux(c.rolling == 0))
	case strings.HasPrefix(path, "/apis/apps/v1/namespaces/flux-system/deployments/"):
		tag, ok := c.tags[path[strings.LastIndex(path, "/")+1:]]
		if !ok {
			http.NotFound(w, r)
			return
		}
		up := 1
		if c.rolling > 0 {
			c.rolling, up = c.rolling-1, 0
		}
		image := "registry.example/fluxcd/controller"
		if tag != "" {
			image += ":" + tag
		}
		answer(map[string]any{"metadata": map[string]any{"generation": 1},
			"spec":   map[string]any{"template": map[string]any{"spec": map[string]any{"containers": []any{map[string]any{"name": "manager", "image": image}}}}},
			"status": map[string]any{"observedGeneration": 1, "replicas": 1, "updatedReplicas": up, "availableReplicas": up}})
	case strings.HasPrefix(path, crds) && c.stored[strings.TrimPrefix(path, crds)] != nil:
		plural, group, _ := strings.Cut(strings.TrimPrefix(path, crds), ".")
		answer(map[string]any{"spec": map[string]any{"group": group, "names": map[string]any{"plural": plural},
			"versions": []any{map[string]any{"name": "v2beta2"}, map[string]any{"name": "v2", "storage": true}}},
			"status": map[string]any{"storedVersions": c.stored[strings.TrimPrefix(path, crds)]}})
	case path == hrs+"helmreleases" && r.URL.Query().Get("continue") == "":
		answer(map[string]any{"metadata": map[string]any{"continue": "2"}, "items": []any{}})
	case path == hrs+"helmreleases":
		answer(map[string]any{"items": []any{app}})
	case path == hrs+"namespaces/a/helmreleases/app":
		answer(app)
	default:
		http.NotFound(w, r)
	}
}

const helmDefinition = "helmreleases.helm.toolkit.fluxcd.io"

func older() *cluster {
	c := &cluster{minor: "33", chart: "1.0.0", managed: "helm.toolkit.fluxcd.io/v2beta2",
		stored: map[string][]string{helmDefinition: {"v2beta2", "v2"}}}
	c.roll("2.7.5")
	return c
}

func run(t *testing.T, c *cluster) ([]string, error) {
	t.Helper()
	srv := httptest.NewServer(c)
	defer srv.Close()
	s := &step{api: &apiServer{base: srv.URL, client: srv.Client()}, log: io.Discard,
		interval: time.Millisecond, limit: 500 * time.Millisecond}
	return s.run(context.Background(), []byte(slot))
}

func TestFluxOfTheReleaseIsLeftAlone(t *testing.T) {
	for _, flux := range []string{"2.8.1", "2.8.8"} {
		for _, chart := range []string{"", "1.0.0"} { // also where bp-flux does not exist yet
			c := older()
			c.roll(flux)
			c.chart = chart
			got, err := run(t, c)
			if err != nil || !reflect.DeepEqual(got, []string{"Flux is at 2.8.0 or newer: nothing written"}) {
				t.Errorf("%s: %v, %v", flux, got, err)
			}
			if len(c.writes) != 0 {
				t.Errorf("%s: wrote %q", flux, c.writes)
			}
		}
	}
}

func TestAnOlderFluxMovesBeforeTheStepEnds(t *testing.T) {
	c := older()
	c.reverts, c.conflicts = 2, 2
	got, err := run(t, c)
	if err != nil || !reflect.DeepEqual(got, []string{"Flux moved to the version of the release: bp-flux 9.9.9"}) {
		t.Fatalf("%v, %v", got, err)
	}
	// The objects first, then the record of the stored versions, then bp-flux:
	// the API server refuses the newer definitions in any other order.
	move := `bp-flux {"spec":{"chart":{"spec":{"chart":"bp-flux","version":"9.9.9"}},"interval":"15m"}}`
	want := []string{
		`app {"metadata":{"managedFields":[{"apiVersion":"helm.toolkit.fluxcd.io/v2","manager":"m"}],"resourceVersion":"7"}}`,
		helmDefinition + `/status {"status":{"storedVersions":["v2"]}}`,
		move, move, move, // the older kit wrote its own back twice
	}
	if !reflect.DeepEqual(c.writes, want) {
		t.Errorf("writes\n%s\nwant\n%s", strings.Join(c.writes, "\n"), strings.Join(want, "\n"))
	}
	if c.rolling != 0 {
		t.Error("the step ended while a controller was still rolling out")
	}
	// Once more: nothing.
	c.writes = nil
	if _, err := run(t, c); err != nil || len(c.writes) != 0 {
		t.Errorf("second run: %v, wrote %q", err, c.writes)
	}
}

// The way of an installation below Floor. Step 2 of the runbook suspends
// bp-flux and only step 6, after the kit, resumes it. So the Job is made again
// after step 5: with Flux at the release's version it ends and the kit follows.
// After step 4 it would refuse the suspended bp-flux, and the kit would wait
// for the Job while the Job waits for step 6.
func TestTheWayByHandEndsWithTheKit(t *testing.T) {
	c := older()
	c.roll("2.6.4")
	_, err := run(t, c)
	const message = "do steps 1 to 5 of the runbooks, section 2.7.1, by hand, then delete the Job flux-first, Flux makes it again; do step 6 once the kit is applied"
	if err == nil || !strings.Contains(err.Error(), message) {
		t.Errorf("below the floor: %v", err)
	}
	raw, err := os.ReadFile(tree + "docs/RUNBOOKS.md")
	if err != nil {
		t.Fatal(err)
	}
	const text = "do steps 1 to 5 by hand, then delete the Job, and do step 6 once the kit is applied"
	if !strings.Contains(string(raw), text) {
		t.Errorf("section 2.7.1 of the runbooks does not say %q", text)
	}

	c.suspended = true // step 2
	c.roll("2.7.5")    // steps 3 and 4
	if _, err := run(t, c); err == nil || !strings.Contains(err.Error(), "under way, go on with step 5") {
		t.Errorf("after step 4: %v", err)
	}
	c.roll("2.8.8") // step 5
	if _, err := run(t, c); err != nil {
		t.Errorf("after step 5: %v", err)
	}
	if len(c.writes) != 0 {
		t.Errorf("wrote %q", c.writes)
	}
}

func TestWhatNoRetryChangesFailsAtOnceAndWritesNothing(t *testing.T) {
	for name, tc := range map[string]struct {
		set  func(*cluster)
		want string
	}{
		"below the floor":      {func(c *cluster) { c.roll("2.6.4") }, "older than Flux 2.7.0"},
		"suspended":            {func(c *cluster) { c.suspended = true }, "is suspended"},
		"no bp-flux":           {func(c *cluster) { c.chart = "" }, "does not exist"},
		"an older Kubernetes":  {func(c *cluster) { c.minor = "32+" }, "needs 1.33"},
		"an image without tag": {func(c *cluster) { c.tags["helm-controller"] = "" }, "no version tag"},
	} {
		c := older()
		tc.set(c)
		_, err := run(t, c)
		if err == nil || errors.Is(err, ops.ErrTransient) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", name, err)
		}
		if len(c.writes) != 0 {
			t.Errorf("%s: wrote %q", name, c.writes)
		}
	}
}

func TestAFluxThatDoesNotMoveIsTriedAgain(t *testing.T) {
	c := older()
	c.stuck = true
	if _, err := run(t, c); !errors.Is(err, ops.ErrTransient) || !strings.Contains(fmt.Sprint(err), "still waiting") {
		t.Errorf("err = %v", err)
	}
	c = older()
	c.roll("2.8.8")
	delete(c.tags, "helm-controller")
	if _, err := run(t, c); !errors.Is(err, ops.ErrTransient) || !strings.Contains(fmt.Sprint(err), "helm-controller does not exist") {
		t.Errorf("a missing controller: %v", err)
	}
}

func TestImageVersion(t *testing.T) {
	for image, want := range map[string]string{
		"ghcr.io/fluxcd/helm-controller:v1.5.5":                                       "v1.5.5",
		"registry.example:5000/fluxcd/helm-controller:v1.5.5@sha256:0123456789abcdef": "v1.5.5",
		"registry.example:5000/fluxcd/helm-controller":                                "",
		"ghcr.io/fluxcd/helm-controller:latest":                                       "",
	} {
		v, err := imageVersion(image)
		if (err != nil) != (want == "") || (err == nil && v.String() != want) {
			t.Errorf("%s: %v, %v", image, v, err)
		}
	}
}

// The slot of this tree is what the Job mounts.
func TestTheSlotOfTheTreeIsReadable(t *testing.T) {
	raw, err := os.ReadFile(tree + "clusters/_template/bootstrap-kit/03-flux.yaml")
	if err != nil {
		t.Fatal(err)
	}
	spec, chart, err := releaseSpec(raw)
	if err != nil || chart == "" || spec["interval"] == nil {
		t.Fatalf("%q, %v", chart, err)
	}
	if text, _ := json.Marshal(spec); strings.Contains(string(text), "${") {
		t.Error("the spec of bp-flux holds a reference: the Job gets the slot without the installation's values")
	}
}

func TestTheRightsNameTheDefinitionsOfTheCommand(t *testing.T) {
	raw, err := os.ReadFile(tree + "clusters/_template/bootstrap-secrets/flux-first-rbac.yaml")
	if err != nil {
		t.Fatal(err)
	}
	listed := map[string]bool{}
	named := 0
	for _, doc := range strings.Split(string(raw), "\n---\n") {
		var role struct {
			Kind  string `json:"kind"`
			Rules []struct {
				APIGroups     []string `json:"apiGroups"`
				Resources     []string `json:"resources"`
				ResourceNames []string `json:"resourceNames"`
			} `json:"rules"`
		}
		if err := yaml.Unmarshal([]byte(doc), &role); err != nil {
			t.Fatal(err)
		}
		if role.Kind != "ClusterRole" {
			continue
		}
		for _, r := range role.Rules {
			if r.APIGroups[0] == "apiextensions.k8s.io" {
				named++
				if !reflect.DeepEqual(r.ResourceNames, definitions) {
					t.Errorf("%v names %v", r.Resources, r.ResourceNames)
				}
				continue
			}
			for _, plural := range r.Resources {
				listed[plural+"."+r.APIGroups[0]] = true
			}
		}
	}
	got := make([]string, 0, len(listed))
	for n := range listed {
		got = append(got, n)
	}
	sort.Strings(got)
	if named != 2 || !reflect.DeepEqual(got, definitions) {
		t.Errorf("%d rules on definitions; the objects of %v", named, got)
	}
}
