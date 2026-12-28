package controller

// ADR-0030 M7 — an Organization gets its agent runtime with its install. The
// kit's release is loaded as the kit file declares it, so a rename, a move or
// another field path in the kit fails these tests.

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/organization/internal/gitops"
	"github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
	"github.com/openova-io/openova/core/controllers/pkg/gitea"
)

const kitKagentFile = "../../../../../clusters/_template/bootstrap-kit/86-bp-kagent.yaml"

// kitKagentRelease is the kit's cluster half of bp-kagent and its version.
func kitKagentRelease(t *testing.T) (*unstructured.Unstructured, string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.FromSlash(kitKagentFile))
	if err != nil {
		t.Fatalf("read the kit file: %v", err)
	}
	for _, part := range strings.Split("\n"+string(raw), "\n---") {
		obj := map[string]any{}
		if err := yaml.Unmarshal([]byte(part), &obj); err != nil {
			t.Fatalf("%s: %v", kitKagentFile, err)
		}
		u := &unstructured.Unstructured{Object: obj}
		if len(obj) == 0 || u.GetKind() != "HelmRelease" {
			continue
		}
		if !isKitKagent(u) {
			continue // the CRDs and the node half are releases of the same chart
		}
		if chart, _, _ := unstructured.NestedString(obj, "spec", "chart", "spec", "chart"); chart != "bp-kagent" {
			t.Fatalf("the kit's release %s/%s installs %q", kitKagentNamespace, kitKagentName, chart)
		}
		v := chartVersionOf(u)
		if !gitops.IsExactChartVersion(v) {
			t.Fatalf("the kit's bp-kagent release has version %q", v)
		}
		return u, v
	}
	t.Fatalf("vacuity: %s declares no HelmRelease %s/%s", kitKagentFile, kitKagentNamespace, kitKagentName)
	return nil, ""
}

func storedConditionOf(t *testing.T, r *Reconciler, name, typ string) orgapi.Condition {
	t.Helper()
	var org orgapi.Organization
	if err := r.Get(context.Background(), types.NamespacedName{Name: name}, &org); err != nil {
		t.Fatalf("get organization: %v", err)
	}
	for _, c := range org.Status.Conditions {
		if c.Type == typ {
			return c
		}
	}
	t.Fatalf("no condition %s in %+v", typ, org.Status.Conditions)
	return orgapi.Condition{}
}

// regionFileDocs is what Git holds for the Organization in one region.
func regionFileDocs(t *testing.T, r *Reconciler, fg *fakeRegionGit, org *orgapi.Organization, region string) []*unstructured.Unstructured {
	t.Helper()
	owner, repo := r.sovereignRegionRepo()
	data, ok := fg.get(owner + "/" + repo + "/" + perOrgRegionFilePath(r.regionFQDN(org), region, org.Spec.Slug))
	if !ok {
		t.Fatalf("no file for region %s", region)
	}
	return decodeDocs(t, data)
}

func acmeRepo(gs *giteaServer) {
	gs.orgs["acme"] = gitea.Org{ID: 42, Username: "acme", FullName: "ACME Corp"}
	gs.repos["acme/catalyst-tenant"] = gitea.Repo{ID: 7, Name: "catalyst-tenant", FullName: "acme/catalyst-tenant", DefaultBranch: "main"}
}

// The condition follows the Organization's own release from the kit's absence
// to Ready, and the reconcile goes through at every step.
func TestAgentRuntimeConditionIsReadBack(t *testing.T) {
	ctx := context.Background()
	r, gs, _ := makeReconciler(t, sampleOrg())
	acmeRepo(gs)
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "acme"}}
	step := func(wantStatus, wantReason, wantInMessage string) {
		t.Helper()
		res, err := r.Reconcile(ctx, req)
		if err != nil {
			t.Fatalf("reconcile: %v", err)
		}
		// The watch announces the workers; no timer shorter than the safety net does.
		if res.Requeue || res.RequeueAfter != 0 && res.RequeueAfter < 10*time.Minute {
			t.Fatalf("%s: the next look comes after %s", wantReason, res.RequeueAfter)
		}
		c := storedConditionOf(t, r, "acme", agentRuntimeConditionType)
		if c.Status != wantStatus || c.Reason != wantReason || !strings.Contains(c.Message, wantInMessage) {
			t.Fatalf("condition %+v, want %s %s with %q", c, wantStatus, wantReason, wantInMessage)
		}
	}

	step("False", "AgentPlatformAbsent", "flux-system/bp-kagent")

	kit, pin := kitKagentRelease(t)
	if err := r.Create(ctx, kit); err != nil {
		t.Fatal(err)
	}
	step("False", "Pending", "acme/bp-kagent")

	hr := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{
		"chart": map[string]any{"spec": map[string]any{"version": pin}}}}}
	hr.SetGroupVersionKind(helmReleaseGVK)
	hr.SetNamespace("acme")
	hr.SetName(gitops.AgentRuntimeRelease)
	hr.SetGeneration(2)
	ready := func(observed int64, status, message string) {
		hr.Object["status"] = map[string]any{"observedGeneration": observed, "conditions": []any{
			map[string]any{"type": "Ready", "status": status, "message": message}}}
	}
	ready(2, "False", "context deadline exceeded")
	if err := r.Create(ctx, hr); err != nil {
		t.Fatal(err)
	}
	step("False", "NotReady", "context deadline exceeded")

	// Ready of an older generation is not Ready of this one.
	ready(1, "True", "installed")
	if err := r.Update(ctx, hr); err != nil {
		t.Fatal(err)
	}
	step("False", "NotReady", "acme/bp-kagent")

	ready(2, "True", "installed")
	if err := r.Update(ctx, hr); err != nil {
		t.Fatal(err)
	}
	// A Ready release says that its objects are applied, not that a worker runs.
	step("False", "WorkersPending", "acme/kagent-default does not exist yet")

	workerPool := func(namespace string, replicas int64) *unstructured.Unstructured {
		p := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"replicas": replicas}}}
		p.SetGroupVersionKind(workerPoolGVK)
		p.SetNamespace(namespace)
		p.SetName("kagent-default")
		return p
	}
	// The pool of the same name in the Organization's namespace has no worker.
	if err := r.Create(ctx, workerPool("acme", 0)); err != nil {
		t.Fatal(err)
	}
	step("False", "WorkersPending", "does not exist yet")

	pool := workerPool(gitops.AgentWorkerNamespace("acme"), 1)
	if err := r.Create(ctx, pool); err != nil {
		t.Fatal(err)
	}
	step("False", "WorkersPending", "reports 0 of 1 workers ready")

	pool.Object["status"] = map[string]any{"replicas": int64(1), "readyReplicas": int64(1)}
	if err := r.Update(ctx, pool); err != nil {
		t.Fatal(err)
	}
	step("True", "ReleaseReady", pin)

	_ = unstructured.SetNestedField(hr.Object, "0.0.1", "spec", "chart", "spec", "version")
	if err := r.Update(ctx, hr); err != nil {
		t.Fatal(err)
	}
	step("False", "Updating", pin)
}

// The version of the render is the kit's; an unreadable version is an error,
// so no running runtime is taken out of Git because of it.
func TestAgentRuntimeVersionIsTheKits(t *testing.T) {
	kit, pin := kitKagentRelease(t)
	r, _, _ := makeReconciler(t, sampleOrg(), kit)
	in, err := r.agentRuntimeInputs(context.Background())
	if err != nil || in == nil || in.ChartVersion != pin {
		t.Fatalf("inputs %+v %v, want version %s", in, err, pin)
	}
	loose := kit.DeepCopy()
	_ = unstructured.SetNestedField(loose.Object, "*", "spec", "chart", "spec", "version")
	r, _, _ = makeReconciler(t, sampleOrg(), loose)
	if in, err := r.agentRuntimeInputs(context.Background()); err == nil {
		t.Fatalf("version * gives %+v and no error", in)
	}
}

// The workers' namespace is privileged, so it carries no label that gives an
// Organization's members a role in it, and only the home region has it.
func TestAgentWorkerNamespaceInTheHomeRegionOnly(t *testing.T) {
	ctx := context.Background()
	kit, _ := kitKagentRelease(t)
	for _, withKit := range []bool{true, false} {
		org := sampleOrg()
		r, _, _ := makeReconciler(t, org)
		if withKit {
			r, _, _ = makeReconciler(t, org, kit.DeepCopy())
		}
		r.GiteaInClusterURL = "http://gitea.example"
		r.FluxGiteaSecretRef = "openova-org-tenants-git-auth"
		fg := ensureTestRegionWiring(r)
		if err := r.reconcilePerOrgFlux(ctx, org); err != nil {
			t.Fatal(err)
		}
		found := 0
		for _, region := range r.Regions.IDs() {
			for _, o := range regionFileDocs(t, r, fg, org, region) {
				if o.GetKind() != "Namespace" || o.GetName() != gitops.AgentWorkerNamespace(org.Spec.Slug) {
					continue
				}
				found++
				if region != r.perOrgHomeRegion() {
					t.Errorf("region %s has the workers' namespace", region)
				}
				l := o.GetLabels()
				if l["pod-security.kubernetes.io/enforce"] != "privileged" || l[agentWorkersOfLabel] != org.Spec.Slug {
					t.Errorf("labels %v", l)
				}
				for _, k := range []string{"openova.io/organization", "openova.io/org"} {
					if _, ok := l[k]; ok {
						t.Errorf("the workers' namespace carries %s: members would get their role in it", k)
					}
				}
			}
		}
		want := 0
		if withKit {
			want = 1
		}
		if found != want {
			t.Errorf("kit release present %v: %d workers' namespaces, want %d", withKit, found, want)
		}
	}
}

// The Substrate controller holds no write right of its own, so the namespace of
// the workers carries its grant, in the same file: one RoleBinding for that one
// ServiceAccount, in the home region only, to a ClusterRole the kit declares
// with the writes a WorkerPool needs.
func TestAgentWorkerNamespaceCarriesTheControllersGrant(t *testing.T) {
	kit, _ := kitKagentRelease(t)
	org := sampleOrg()
	r, _, _ := makeReconciler(t, org, kit)
	r.GiteaInClusterURL = "http://gitea.example"
	r.FluxGiteaSecretRef = "openova-org-tenants-git-auth"
	fg := ensureTestRegionWiring(r)
	if err := r.reconcilePerOrgFlux(context.Background(), org); err != nil {
		t.Fatal(err)
	}
	var grants []*unstructured.Unstructured
	for _, region := range r.Regions.IDs() {
		for _, o := range regionFileDocs(t, r, fg, org, region) {
			if o.GetKind() != "RoleBinding" && o.GetKind() != "ClusterRoleBinding" {
				continue
			}
			subjects, _, _ := unstructured.NestedSlice(o.Object, "subjects")
			for _, s := range subjects {
				if s.(map[string]any)["name"] == "ate-controller" {
					if region != r.perOrgHomeRegion() {
						t.Errorf("region %s has the grant", region)
					}
					grants = append(grants, o)
				}
			}
		}
	}
	if len(grants) != 1 {
		t.Fatalf("%d grants for the Substrate controller, want 1", len(grants))
	}
	g := grants[0]
	if g.GetKind() != "RoleBinding" || g.GetNamespace() != gitops.AgentWorkerNamespace(org.Spec.Slug) {
		t.Errorf("the grant is a %s in %q", g.GetKind(), g.GetNamespace())
	}
	subjects, _, _ := unstructured.NestedSlice(g.Object, "subjects")
	if want := []any{map[string]any{"kind": "ServiceAccount", "name": "ate-controller", "namespace": "ate-system"}}; !reflect.DeepEqual(subjects, want) {
		t.Errorf("subjects %v, want %v", subjects, want)
	}
	roleKind, _, _ := unstructured.NestedString(g.Object, "roleRef", "kind")
	role, _, _ := unstructured.NestedString(g.Object, "roleRef", "name")
	if roleKind != "ClusterRole" {
		t.Errorf("roleRef kind %q", roleKind)
	}
	for _, need := range [][3]string{
		{"ate.dev", "workerpools/status", "update"},
		{"apps", "deployments", "create"},
		{"", "serviceaccounts", "create"},
		{"networking.k8s.io", "networkpolicies", "create"},
	} {
		if !kitClusterRoleAllows(t, role, need[0], need[1], need[2]) {
			t.Errorf("the kit's ClusterRole %s does not allow %s %s", role, need[2], need[1])
		}
	}
	// The Organization controller reads the pool back and writes none.
	const own = "organization-controller-agent-space"
	for _, verb := range []string{"get", "list", "watch"} {
		if !kitClusterRoleAllows(t, own, "ate.dev", "workerpools", verb) {
			t.Errorf("the kit's ClusterRole %s cannot %s WorkerPools", own, verb)
		}
	}
	for _, verb := range []string{"create", "update", "patch", "delete"} {
		if kitClusterRoleAllows(t, own, "ate.dev", "workerpools", verb) {
			t.Errorf("the kit's ClusterRole %s may %s a WorkerPool", own, verb)
		}
	}
}

// kitClusterRoleAllows reports whether the ClusterRole the kit file declares
// allows the verb. A ClusterRole the file does not declare is an error.
func kitClusterRoleAllows(t *testing.T, name, group, res, verb string) bool {
	t.Helper()
	raw, err := os.ReadFile(filepath.FromSlash(kitKagentFile))
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range strings.Split("\n"+string(raw), "\n---") {
		var role rbacv1.ClusterRole
		if yaml.Unmarshal([]byte(part), &role) != nil || role.Kind != "ClusterRole" || role.Name != name {
			continue
		}
		for _, rule := range role.Rules {
			if slices.Contains(rule.APIGroups, group) && slices.Contains(rule.Resources, res) && slices.Contains(rule.Verbs, verb) {
				return true
			}
		}
		return false
	}
	t.Fatalf("%s declares no ClusterRole %s", kitKagentFile, name)
	return false
}

// A version change of the kit's release wakes every Organization; an
// Organization's own release wakes that Organization.
func TestAgentRuntimeWatches(t *testing.T) {
	ctx := context.Background()
	kit, _ := kitKagentRelease(t)
	second := sampleOrg()
	second.Name, second.Spec.Slug = "beta", "beta"
	second.UID, second.ResourceVersion = "", ""
	r, _, _ := makeReconciler(t, sampleOrg(), second)
	acme := reconcile.Request{NamespacedName: types.NamespacedName{Name: "acme"}}
	beta := reconcile.Request{NamespacedName: types.NamespacedName{Name: "beta"}}

	if got := r.organizationsForHelmRelease(ctx, kit); !reflect.DeepEqual(got, []reconcile.Request{acme, beta}) {
		t.Errorf("the kit's release maps to %v", got)
	}
	own := kit.DeepCopy()
	own.SetNamespace("beta")
	if got := r.organizationsForHelmRelease(ctx, own); !reflect.DeepEqual(got, []reconcile.Request{beta}) {
		t.Errorf("an Organization's release maps to %v", got)
	}
	bumped := kit.DeepCopy()
	_ = unstructured.SetNestedField(bumped.Object, "9.9.9", "spec", "chart", "spec", "version")
	if !helmReleaseChanged().Update(event.UpdateEvent{ObjectOld: kit, ObjectNew: bumped}) {
		t.Error("a version change of the kit's release does not pass the watch")
	}
}
