package controller

// The reconciler's output, byte for byte, for one Application of every
// placement kind and of every state the run loop treats differently: the
// Kubernetes writes (status, finalizer, the placement rewrite, deletes) and
// the Git commits (paths, operations, file contents, messages), pass by pass.
//
// testdata/reconcile-output.golden was written by THIS test from the code of
// main before the controller moved onto controller-runtime (UPDATE_GOLDEN=1).
// The move may change the output in exactly one way: every HelmRelease of a
// region file carries the two labels that name its Application. The test
// therefore removes those two label lines before it compares, and checks
// separately that every HelmRelease carries them with the right values.
//
// Later changes are in the golden itself: every release has its release
// fence, a CiliumNetworkPolicy, beside its HelmRelease (release_fence.go);
// the release of an Application without a fan-out has the deadline and the
// function test the fan-out's has; every release names the account of its
// namespace, creates no namespace, and the file of that account is committed
// with it (release_account.go). The account's file is the same for every
// Application of a namespace: the golden names it and release_account_test.go
// reads what it grants.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	topo "github.com/openova-io/openova/core/controllers/application/internal/render"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
)

const goldenOutputFile = "testdata/reconcile-output.golden"

var (
	goldenTimestamp = regexp.MustCompile(`\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?Z`)
	goldenOwnerLine = regexp.MustCompile(`(?m)^    \| +apps\.openova\.io/application(-namespace)?: .*\n`)
)

// goldenWorld is one fixture: its objects, the passes it is driven through
// and, between passes, what Flux or a user does.
type goldenWorld struct {
	name string
	objs []*unstructured.Unstructured
	app  [2]string // namespace, name
	// steps run in order; a nil step is a reconcile pass.
	steps []func(t *testing.T, r *Reconciler, fg *fakeGitea)
}

// peerObserverStub answers every peer region's GET /v1/serving with True, so
// a multi-region fixture's output does not depend on name resolution.
func peerObserverStub(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		region := strings.SplitN(strings.TrimPrefix(req.URL.Path, "/"), "/", 2)[0]
		_ = json.NewEncoder(w).Encode(map[string]string{
			"region": region, "status": "True", "reason": "Serving", "message": "peer region answers",
		})
	}))
	t.Cleanup(srv.Close)
	return srv
}

// fluxReady stands in for every region's Flux: it applies the committed
// region files and reports each HelmRelease Ready=True.
func fluxReady(status string) func(t *testing.T, r *Reconciler, fg *fakeGitea) {
	return func(t *testing.T, r *Reconciler, fg *fakeGitea) {
		t.Helper()
		fg.mu.Lock()
		var orgs []string
		for key := range fg.repos {
			if strings.HasSuffix(key, "/catalyst-tenant") {
				orgs = append(orgs, strings.TrimSuffix(key, "/catalyst-tenant"))
			}
		}
		fg.mu.Unlock()
		sort.Strings(orgs)
		for _, org := range orgs {
			for _, region := range r.Cfg.Regions.IDs() {
				for _, o := range fluxApplyRegion(t, r, fg, org, region) {
					if o.GetKind() != "HelmRelease" {
						continue
					}
					setHRReady(t, r, o.GetNamespace(), o.GetName(), status)
				}
			}
		}
	}
}

func setHRReady(t *testing.T, r *Reconciler, ns, name, status string) {
	t.Helper()
	ctx := context.Background()
	res := r.Dynamic.Resource(FluxHelmReleaseGVR).Namespace(ns)
	cur, err := res.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get HelmRelease %s/%s: %v", ns, name, err)
	}
	cur.Object["status"] = map[string]interface{}{
		"observedGeneration": int64(1),
		"conditions": []interface{}{map[string]interface{}{
			"type": "Ready", "status": status, "reason": "InstallSucceeded", "message": "Helm install succeeded",
		}},
	}
	if _, err := res.UpdateStatus(ctx, cur, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("set HelmRelease %s/%s ready: %v", ns, name, err)
	}
}

func markDeleted(t *testing.T, r *Reconciler, _ *fakeGitea, ns, name string) {
	t.Helper()
	cur := readApp(t, r, ns, name)
	now := metav1.Now()
	cur.SetDeletionTimestamp(&now)
	if _, err := r.Dynamic.Resource(ApplicationGVR).Namespace(ns).
		Update(context.Background(), cur, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("set deletion timestamp: %v", err)
	}
}

func failingHR(ns, name string) *unstructured.Unstructured {
	hr := &unstructured.Unstructured{}
	hr.SetAPIVersion("helm.toolkit.fluxcd.io/v2")
	hr.SetKind("HelmRelease")
	hr.SetNamespace(ns)
	hr.SetName(name)
	hr.Object["status"] = map[string]interface{}{
		"conditions": []interface{}{map[string]interface{}{
			"type": "Ready", "status": "False", "reason": "InstallFailed", "message": "chart pull failed: 401 Unauthorized",
		}},
	}
	return hr
}

// goldenWorlds is the fixed set: one Application per placement kind
// (single-region, active-active, active-hotstandby, active-passive, a
// topology fan-out), one bootstrap-owned, one being deleted, one whose
// HelmRelease fails and one whose Environment is missing.
func goldenWorlds() []goldenWorld {
	acme := func(extra ...*unstructured.Unstructured) []*unstructured.Unstructured {
		return append([]*unstructured.Unstructured{makeEnv("acme-prod", "acme", "prod"), makeOrg("acme")}, extra...)
	}
	two := []string{"hetzner-fsn-rtz-prod", "hetzner-nbg-rtz-prod"}
	one := []string{"hetzner-fsn-rtz-prod"}
	return []goldenWorld{
		{
			name: "single-region",
			objs: acme(makeBlueprint("bp-wordpress", "1.2.3", nil, []string{"single-region", "active-active"}),
				makeApp("acme", "site", "acme-prod", "bp-wordpress", "1.2.3", "single-region", one, map[string]interface{}{"replicas": int64(3)})),
			app:   [2]string{"acme", "site"},
			steps: []func(*testing.T, *Reconciler, *fakeGitea){nil, fluxReady("True"), nil},
		},
		{
			name: "active-active",
			objs: acme(makeBlueprint("bp-api", "2.0.0", nil, []string{"active-active"}),
				makeApp("acme", "api", "acme-prod", "bp-api", "2.0.0", "active-active", two, map[string]interface{}{"replicas": int64(2)})),
			app:   [2]string{"acme", "api"},
			steps: []func(*testing.T, *Reconciler, *fakeGitea){nil, fluxReady("True"), nil},
		},
		{
			name: "active-hotstandby",
			objs: acme(makeBlueprint("bp-pg", "1.0.0", nil, []string{"active-hotstandby"}),
				makeApp("acme", "db", "acme-prod", "bp-pg", "1.0.0", "active-hotstandby", two, map[string]interface{}{"replicas": int64(3)})),
			app:   [2]string{"acme", "db"},
			steps: []func(*testing.T, *Reconciler, *fakeGitea){nil, fluxReady("True"), nil},
		},
		{
			name: "active-passive",
			objs: acme(makeBlueprint("bp-cache", "1.0.0", nil, []string{"active-passive"}),
				makeApp("acme", "cache", "acme-prod", "bp-cache", "1.0.0", "active-passive", two, map[string]interface{}{"replicas": int64(1)})),
			app:   [2]string{"acme", "cache"},
			steps: []func(*testing.T, *Reconciler, *fakeGitea){nil},
		},
		{
			name: "topology-fan-out",
			objs: []*unstructured.Unstructured{
				makeBlueprintWithActiveHotStandbyTopology("bp-grafana", "1.0.6", "mgmt", []string{"mgmt-A", "mgmt-B"}),
				makeMultiRegionEnv("acme-prod", "acme", "prod"), makeOrg("acme"),
				makeApp("acme", "obs", "acme-prod", "bp-grafana", "1.0.6", "active-hotstandby",
					[]string{"hetzner-fsn-rtz-prod", "hetzner-nbg-rtz-prod"}, nil),
			},
			app:   [2]string{"acme", "obs"},
			steps: []func(*testing.T, *Reconciler, *fakeGitea){nil, fluxReady("True"), nil},
		},
		{
			name: "bootstrap-owned",
			objs: []*unstructured.Unstructured{
				makeBootstrapOwnedApp("catalyst", "shared-pg", "bp-postgres-shared", "flux-system"),
				makeSlotHR("flux-system", "bp-postgres-shared", "True", "Helm install succeeded"),
			},
			app:   [2]string{"catalyst", "shared-pg"},
			steps: []func(*testing.T, *Reconciler, *fakeGitea){nil},
		},
		{
			name: "being-deleted",
			objs: acme(makeBlueprint("bp-wp", "1.0.0", nil, []string{"single-region"}),
				makeApp("acme", "blog", "acme-prod", "bp-wp", "1.0.0", "single-region", one, map[string]interface{}{"replicas": int64(1)})),
			app: [2]string{"acme", "blog"},
			steps: []func(*testing.T, *Reconciler, *fakeGitea){nil, func(t *testing.T, r *Reconciler, fg *fakeGitea) {
				markDeleted(t, r, fg, "acme", "blog")
			}, nil},
		},
		{
			name: "helmrelease-failing",
			objs: acme(makeBlueprint("bp-wordpress", "1.2.3", nil, []string{"single-region"}),
				makeApp("acme", "shop", "acme-prod", "bp-wordpress", "1.2.3", "single-region", one, map[string]interface{}{"replicas": int64(1)}),
				failingHR("acme", "shop")),
			app:   [2]string{"acme", "shop"},
			steps: []func(*testing.T, *Reconciler, *fakeGitea){nil},
		},
		{
			name: "environment-missing",
			objs: []*unstructured.Unstructured{makeOrg("acme"),
				makeBlueprint("bp-wp", "1.0.0", nil, []string{"single-region"}),
				makeApp("acme", "wiki", "acme-dev", "bp-wp", "1.0.0", "single-region", one, nil)},
			app:   [2]string{"acme", "wiki"},
			steps: []func(*testing.T, *Reconciler, *fakeGitea){nil},
		},
	}
}

// goldenPass is one reconcile pass the way the run loop drives it: the
// Application is read from the API by its key, then Reconcile runs.
func goldenPass(t *testing.T, r *Reconciler, ns, name string) error {
	t.Helper()
	cur, err := r.Dynamic.Resource(ApplicationGVR).Namespace(ns).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	return r.Reconcile(context.Background(), cur)
}

// goldenWrites renders the Kubernetes writes of the fake client since its
// last ClearActions, one line each, and the Git commits from index from.
func goldenWrites(t *testing.T, dyn *dynamicfake.FakeDynamicClient, fg *fakeGitea, from int) []string {
	t.Helper()
	var out []string
	for _, a := range dyn.Actions() {
		switch a.GetVerb() {
		case "get", "list", "watch":
			continue
		}
		line := fmt.Sprintf("k8s %s %s", a.GetVerb(), a.GetResource().Resource)
		if s := a.GetSubresource(); s != "" {
			line += "/" + s
		}
		line += " " + a.GetNamespace()
		switch act := a.(type) {
		case k8stesting.CreateAction: // an UpdateAction is one too: both carry the written object
			b, err := json.Marshal(act.GetObject())
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			line += " " + string(b)
		case k8stesting.DeleteAction:
			line += " " + act.GetName()
		case k8stesting.PatchAction:
			line += " " + act.GetName() + " " + string(act.GetPatch())
		}
		out = append(out, line)
	}
	fg.mu.Lock()
	commits := append([]gitwrite.Change(nil), fg.commits[from:]...)
	fg.mu.Unlock()
	for _, c := range commits {
		// ChangeID is random per change; every other field is output.
		out = append(out, fmt.Sprintf("git commit %s/%s@%s scope=%v via=%s author=%v trailers=%v mode=%q: %s",
			c.Repo.Owner, c.Repo.Name, c.Repo.Branch, c.Scope, c.Via, c.Author, c.Trailers, c.Mode, c.Summary))
		for _, f := range c.Files {
			out = append(out, fmt.Sprintf("  file %s %s ifMatch=%q", f.Op, f.Path, f.IfMatch))
			if strings.Contains(f.Path, "/_release-account-") {
				continue
			}
			for _, l := range strings.SplitAfter(string(f.Content), "\n") {
				if l != "" {
					out = append(out, "    | "+strings.TrimSuffix(l, "\n"))
				}
			}
		}
	}
	return out
}

// goldenOutput drives every world and returns the whole output, with
// wall-clock times replaced and, when strip is set, the two owner labels of
// the HelmReleases removed.
func goldenOutput(t *testing.T, check func(w goldenWorld, files map[string][]byte)) string {
	t.Helper()
	var b strings.Builder
	for _, w := range goldenWorlds() {
		fg := newFakeGitea()
		fg.orgsExist["acme"] = true
		r := newReconciler(t, fg, w.objs...)
		r.Cfg.PeerObserverURLTemplate = peerObserverStub(t).URL + "/{region}"
		dyn := r.Dynamic.(*dynamicfake.FakeDynamicClient)
		fmt.Fprintf(&b, "== %s\n", w.name)
		n := 0
		for _, step := range w.steps {
			if step != nil {
				step(t, r, fg)
				continue
			}
			n++
			dyn.ClearActions()
			fg.mu.Lock()
			from := len(fg.commits)
			fg.mu.Unlock()
			err := goldenPass(t, r, w.app[0], w.app[1])
			fmt.Fprintf(&b, "-- pass %d: err=%v\n", n, err)
			for _, line := range goldenWrites(t, dyn, fg, from) {
				b.WriteString(line)
				b.WriteString("\n")
			}
		}
		if check != nil {
			files := map[string][]byte{}
			fg.mu.Lock()
			for key, branches := range fg.repos {
				for path, data := range branches["main"] {
					files[key+"/"+path] = data
				}
			}
			fg.mu.Unlock()
			check(w, files)
		}
	}
	return goldenTimestamp.ReplaceAllString(b.String(), "<time>")
}

func TestReconcileOutputGolden(t *testing.T) {
	stamped := 0
	update := os.Getenv("UPDATE_GOLDEN") == "1"
	got := goldenOutput(t, func(w goldenWorld, files map[string][]byte) {
		if update {
			return // main's code writes no owner label; the golden is written without them
		}
		for path, data := range files {
			if !strings.Contains(path, "/catalyst-tenant/regions/") {
				continue
			}
			objs, err := topo.ParseRegionFile(data)
			if err != nil {
				t.Fatalf("%s: %s: %v", w.name, path, err)
			}
			for _, o := range objs {
				if o.GetKind() != "HelmRelease" {
					continue
				}
				// The label keys are spelled out, not read from pkg/regionfile, so
				// this file compiles on the code before the move and can write the
				// golden there.
				name, ns := o.GetLabels()["apps.openova.io/application"], o.GetLabels()["apps.openova.io/application-namespace"]
				ok := name != "" && ns != ""
				if !ok || ns != w.app[0] || name != w.app[1] {
					t.Errorf("%s: %s: HelmRelease %s names Application %q/%q (ok=%v), want %s/%s",
						w.name, path, o.GetName(), ns, name, ok, w.app[0], w.app[1])
				}
				stamped++
			}
		}
	})
	if stamped == 0 && !update {
		t.Fatal("no HelmRelease in any committed region file: the owner-label check checked nothing")
	}
	if update {
		if err := os.WriteFile(goldenOutputFile, []byte(goldenStrip(got)), 0o600); err != nil {
			t.Fatalf("write golden: %v", err)
		}
		return
	}
	want, err := os.ReadFile(goldenOutputFile)
	if err != nil {
		t.Fatalf("read golden: %v", err)
	}
	if stripped := goldenStrip(got); stripped != string(want) {
		gl, wl := strings.Split(stripped, "\n"), strings.Split(string(want), "\n")
		for i := 0; i < len(gl) || i < len(wl); i++ {
			var g, w string
			if i < len(gl) {
				g = gl[i]
			}
			if i < len(wl) {
				w = wl[i]
			}
			if g != w {
				t.Fatalf("output differs from %s at line %d:\n got: %s\nwant: %s", goldenOutputFile, i+1, g, w)
			}
		}
	}
}

// goldenStrip removes the two owner-label lines of the HelmReleases from the
// committed file contents.
func goldenStrip(s string) string {
	return goldenOwnerLine.ReplaceAllString(s, "")
}
