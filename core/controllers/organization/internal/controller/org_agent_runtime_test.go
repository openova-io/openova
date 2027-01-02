package controller

// The installation's own release flux-system/bp-kagent is the one source of the
// version of every Organization's agent runtime. These tests load that release
// as the kit file declares it: a rename, a move or another field path in the
// kit fails them.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/organization/internal/gitops"
	orgapi "github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
	"github.com/openova-io/openova/core/controllers/pkg/gitea"
)

const (
	kitKagentFile   = "../../../../../clusters/_template/bootstrap-kit/86-bp-kagent.yaml"
	runtimeRepoFile = "acme/catalyst-tenant/" + gitops.SharedHostAppsDir + "/" + gitops.AgentRuntimeDoc
)

// kitKagentRelease is the release the controller reads, from the kit file.
func kitKagentRelease(t *testing.T) *unstructured.Unstructured {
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
		if len(obj) > 0 && u.GetKind() == "HelmRelease" && isKitKagent(u) {
			return u
		}
	}
	t.Fatalf("%s declares no HelmRelease %s/%s", kitKagentFile, kitKagentNamespace, kitKagentName)
	return nil
}

func runtimeReconciler(t *testing.T, objs ...client.Object) (*Reconciler, *giteaServer) {
	t.Helper()
	r, gs, _ := makeReconciler(t, append([]client.Object{sampleOrg()}, objs...)...)
	gs.orgs["acme"] = gitea.Org{ID: 42, Username: "acme", FullName: "ACME Corp"}
	gs.repos["acme/catalyst-tenant"] = gitea.Repo{ID: 7, Name: "catalyst-tenant", FullName: "acme/catalyst-tenant", DefaultBranch: "main"}
	return r, gs
}

func runtimeCondOf(t *testing.T, r *Reconciler) orgapi.Condition {
	t.Helper()
	var org orgapi.Organization
	if err := r.Get(context.Background(), types.NamespacedName{Name: "acme"}, &org); err != nil {
		t.Fatal(err)
	}
	if c := conditionOf(&org, agentRuntimeCondition); c != nil {
		return *c
	}
	t.Fatalf("the Organization has no condition %s: %+v", agentRuntimeCondition, org.Status.Conditions)
	return orgapi.Condition{}
}

var acmeRequest = ctrl.Request{NamespacedName: types.NamespacedName{Name: "acme"}}

// An installation without the agent platform makes its Organizations and says
// that they have no runtime; the platform's arrival installs it, in its version
// and from its source.
func TestAgentRuntimeFollowsTheInstallationsPlatform(t *testing.T) {
	ctx := context.Background()
	r, gs := runtimeReconciler(t)
	if _, err := r.Reconcile(ctx, acmeRequest); err != nil {
		t.Fatalf("without the platform: %v", err)
	}
	if gs.createFiles == 0 {
		t.Fatal("without the platform the Organization is not written")
	}
	if _, written := gs.files[runtimeRepoFile]; written {
		t.Fatal("a runtime is written on an installation without the agent platform")
	}
	if c := runtimeCondOf(t, r); c.Status != "False" || c.Reason != agentRuntimeNoPlatform || !strings.Contains(c.Message, "flux-system/bp-kagent") {
		t.Fatalf("without the platform: %+v", c)
	}
	if c := readyOf(t, r.Client, "acme"); strings.Contains(c.Message, "bp-kagent") {
		t.Fatalf("the missing platform holds the Organization's Ready: %+v", c)
	}

	kit := kitKagentRelease(t)
	version := chartVersionOf(kit)
	source, _, _ := unstructured.NestedString(kit.Object, "spec", "chart", "spec", "sourceRef", "name")
	if err := r.Create(ctx, kit); err != nil {
		t.Fatal(err)
	}
	if !helmReleaseChanged().Create(event.CreateEvent{Object: kit}) {
		t.Fatal("the platform's create does not pass the watch")
	}
	if got := r.organizationsForHelmRelease(ctx, kit); !reflect.DeepEqual(got, []reconcile.Request{acmeRequest}) {
		t.Fatalf("the platform's release maps to %v, want every Organization", got)
	}
	if _, err := r.Reconcile(ctx, acmeRequest); err != nil {
		t.Fatal(err)
	}
	if _, written := gs.files[runtimeRepoFile]; !written {
		t.Fatalf("with the platform no %s is written", runtimeRepoFile)
	}
	if c := runtimeCondOf(t, r); c.Status != "False" || c.Reason != agentRuntimeInstalling || !strings.Contains(c.Message, version) {
		t.Fatalf("before Flux made the release: %+v", c)
	}
	rt, err := r.readAgentRuntime(ctx, "")
	if err != nil || rt.inputs == nil || rt.inputs.ChartVersion != version || rt.inputs.SourceName != source || rt.inputs.SourceNamespace != "flux-system" {
		t.Fatalf("read %+v %v, the kit pins %s from %s", rt, err, version, source)
	}
}

// acmeRelease is the Organization's release at a version, with Ready as Flux
// observed it for a generation, or with no status.
func acmeRelease(v string, generation, observed int64, status string) *unstructured.Unstructured {
	hr := watchObject(helmReleaseGVK)
	hr.SetNamespace("acme")
	hr.SetName(gitops.AgentRuntimeChart)
	hr.SetGeneration(generation)
	_ = unstructured.SetNestedField(hr.Object, v, "spec", "chart", "spec", "version")
	if status != "" {
		_ = unstructured.SetNestedSlice(hr.Object, []any{map[string]any{"type": "Ready", "status": status,
			"reason": "SomeReason", "message": "the release's words", "observedGeneration": observed}}, "status", "conditions")
	}
	return hr
}

// agentPool is a WorkerPool that asks for want workers and has have ready.
func agentPool(namespace, name string, want, have int64) *unstructured.Unstructured {
	p := watchObject(workerPoolGVK)
	p.SetNamespace(namespace)
	p.SetName(name)
	p.Object["spec"] = map[string]any{"replicas": want}
	p.Object["status"] = map[string]any{"readyReplicas": have}
	return p
}

// workersOfSlug is the WorkerPool that runs that Organization's agents.
func workersOfSlug(slug string, want, have int64) *unstructured.Unstructured {
	namespace, name := gitops.AgentWorkerPool(slug)
	return agentPool(namespace, name, want, have)
}

// The condition is what Flux reports of the Organization's release, for its
// current specification and in the installation's version, never an assumption:
// workers that run make no release Ready.
func TestAgentRuntimeReadyIsReadBack(t *testing.T) {
	kit := kitKagentRelease(t)
	version := chartVersionOf(kit)
	release := acmeRelease
	for name, c := range map[string]struct {
		hr             *unstructured.Unstructured
		status, reason string
		words          string
	}{
		"ready":                 {release(version, 3, 3, "True"), "True", agentRuntimeReleaseReady, version},
		"no status yet":         {release(version, 1, 0, ""), "False", agentRuntimeInstalling, version},
		"ready for an old spec": {release(version, 4, 3, "True"), "False", agentRuntimeInstalling, version},
		"still progressing":     {release(version, 3, 3, "Unknown"), "False", agentRuntimeInstalling, version},
		"ready in another":      {release("0.0.1", 3, 3, "True"), "False", agentRuntimeInstalling, "0.0.1"},
		"failed":                {release(version, 3, 3, "False"), "False", agentRuntimeReleaseFailed, "the release's words"},
	} {
		r, _ := runtimeReconciler(t, kit.DeepCopy(), c.hr, workersOfSlug("acme", 1, 1))
		if _, err := r.Reconcile(context.Background(), acmeRequest); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := runtimeCondOf(t, r); got.Status != c.status || got.Reason != c.reason || !strings.Contains(got.Message, c.words) {
			t.Errorf("%s: %+v, want %s %s", name, got, c.status, c.reason)
		}
	}
}

// A Ready release says that its objects are applied, not that a worker runs: the
// condition is True only while the Organization's own pool has every worker it
// asks for, and no other pool stands for it. The missing worker holds back
// neither the reconcile nor sets a timer: the watch announces it.
func TestAgentRuntimeWaitsForItsWorkers(t *testing.T) {
	kit := kitKagentRelease(t)
	version := chartVersionOf(kit)
	namespace, name := gitops.AgentWorkerPool("acme")
	for what, c := range map[string]struct {
		pools          []client.Object
		status, reason string
		words          string
	}{
		"no pool":                       {nil, "False", agentRuntimeWorkersPending, namespace + "/" + name + " does not exist yet"},
		"another Organization's":        {[]client.Object{workersOfSlug("beta", 1, 1)}, "False", agentRuntimeWorkersPending, "does not exist yet"},
		"a pool in its own namespace":   {[]client.Object{agentPool("acme", name, 1, 1), agentPool("acme", "kagent-default", 0, 0)}, "False", agentRuntimeWorkersPending, "does not exist yet"},
		"a pool that asks for none":     {[]client.Object{workersOfSlug("acme", 0, 0)}, "False", agentRuntimeWorkersPending, "0 of 0"},
		"a pool with no worker ready":   {[]client.Object{workersOfSlug("acme", 1, 0)}, "False", agentRuntimeWorkersPending, "0 of 1"},
		"a pool with a worker missing":  {[]client.Object{workersOfSlug("acme", 2, 1)}, "False", agentRuntimeWorkersPending, "1 of 2"},
		"a pool with its worker ready":  {[]client.Object{workersOfSlug("acme", 1, 1)}, "True", agentRuntimeReleaseReady, "1 of 1"},
		"a pool with one worker to end": {[]client.Object{workersOfSlug("acme", 1, 2)}, "True", agentRuntimeReleaseReady, version},
	} {
		t.Run(what, func(t *testing.T) {
			r, _ := runtimeReconciler(t, append(c.pools, kit.DeepCopy(), acmeRelease(version, 3, 3, "True"))...)
			if _, err := r.Reconcile(context.Background(), acmeRequest); err != nil {
				t.Fatal(err)
			}
			if got := runtimeCondOf(t, r); got.Status != c.status || got.Reason != c.reason || !strings.Contains(got.Message, c.words) {
				t.Errorf("%+v, want %s %s with %q", got, c.status, c.reason, c.words)
			}
		})
	}
}

// The controller names the pool the chart makes, in the namespace its render
// gives the chart, and may read WorkerPools and write none.
func TestAgentWorkerPoolIsTheCharts(t *testing.T) {
	const helpers = "../../../../../platform/kagent/chart/templates/_helpers.tpl"
	raw, err := os.ReadFile(filepath.FromSlash(helpers))
	if err != nil {
		t.Fatal(err)
	}
	const slugInChart = "{{ .Release.Namespace }}"
	namespace, name := gitops.AgentWorkerPool(slugInChart)
	if want := "{{- define \"kagent.hostedPool\" -}}\n" + name + "\n{{- end }}"; !strings.Contains(string(raw), want) {
		t.Errorf("%s does not define %q", helpers, want)
	}
	if namespace != AgentSpaceNamespace {
		t.Errorf("the workers' namespace is %s, the Substrate's %s", namespace, AgentSpaceNamespace)
	}
	const own = "organization-controller-agent-space"
	for verb, want := range map[string]bool{"get": true, "list": true, "watch": true,
		"create": false, "update": false, "patch": false, "delete": false} {
		if got := kitClusterRoleAllows(t, own, workerPoolGVK.Group, "workerpools", verb); got != want {
			t.Errorf("the kit's ClusterRole %s allows %s of WorkerPools: %v, want %v", own, verb, got, want)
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

// runtimeReadFails fails the read of one object and passes every other.
type runtimeReadFails struct {
	client.Reader
	gvk schema.GroupVersionKind
	key client.ObjectKey
}

func (f runtimeReadFails) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if key == f.key && obj.GetObjectKind().GroupVersionKind() == f.gvk {
		return errors.New("the API server does not answer")
	}
	return f.Reader.Get(ctx, key, obj, opts...)
}

// A read that failed is neither an absent platform nor a ready runtime.
func TestAgentRuntimeFailedReads(t *testing.T) {
	ctx := context.Background()
	r, gs := runtimeReconciler(t, kitKagentRelease(t))
	r.PodReader = runtimeReadFails{r.Client, helmReleaseGVK, client.ObjectKey{Namespace: kitKagentNamespace, Name: kitKagentName}}
	if _, err := r.Reconcile(ctx, acmeRequest); err == nil {
		t.Error("the failed read of the platform's release is not returned for a retry")
	}
	if _, written := gs.files[runtimeRepoFile]; written {
		t.Error("a runtime of an unknown version is written")
	}

	namespace, name := gitops.AgentWorkerPool("acme")
	for _, unread := range []runtimeReadFails{
		{gvk: helmReleaseGVK, key: client.ObjectKey{Namespace: "acme", Name: gitops.AgentRuntimeChart}},
		{gvk: workerPoolGVK, key: client.ObjectKey{Namespace: namespace, Name: name}},
	} {
		kit := kitKagentRelease(t)
		r, _ = runtimeReconciler(t, kit, acmeRelease(chartVersionOf(kit), 3, 3, "True"), workersOfSlug("acme", 1, 1))
		unread.Reader = r.Client
		r.PodReader = unread
		if _, err := r.Reconcile(ctx, acmeRequest); err == nil {
			t.Errorf("%s: the failed readback is not returned for a retry", unread.gvk.Kind)
		}
		if c := runtimeCondOf(t, r); c.Status != "Unknown" || c.Reason != agentRuntimeReadbackFailed || !strings.Contains(c.Message, unread.key.String()) {
			t.Errorf("%s: failed readback: %+v", unread.gvk.Kind, c)
		}
	}
}

// A platform release the runtime cannot follow installs none and says why.
func TestAgentRuntimeOfAnInexactVersion(t *testing.T) {
	kit := kitKagentRelease(t)
	_ = unstructured.SetNestedField(kit.Object, "*", "spec", "chart", "spec", "version")
	r, gs := runtimeReconciler(t, kit)
	if _, err := r.Reconcile(context.Background(), acmeRequest); err != nil {
		t.Fatal(err)
	}
	if _, written := gs.files[runtimeRepoFile]; written {
		t.Error("a runtime of any version is written")
	}
	if c := runtimeCondOf(t, r); c.Reason != agentRuntimeVersionUnknown || !strings.Contains(c.Message, `"*"`) {
		t.Errorf("%+v", c)
	}
}

// The watch passes a change of the platform's version or chart source (the
// cutover moves the source) and no other update of its specification.
func TestAgentRuntimeWatchPassesVersionAndSource(t *testing.T) {
	kit := kitKagentRelease(t)
	p := helmReleaseChanged()
	for name, c := range map[string]struct {
		value string
		path  []string
		pass  bool
	}{
		"the version":  {"9.9.9", []string{"spec", "chart", "spec", "version"}, true},
		"the source":   {"another", []string{"spec", "chart", "spec", "sourceRef", "name"}, true},
		"the interval": {"99m", []string{"spec", "interval"}, false},
	} {
		changed := kit.DeepCopy()
		if err := unstructured.SetNestedField(changed.Object, c.value, c.path...); err != nil {
			t.Fatal(err)
		}
		if got := p.Update(event.UpdateEvent{ObjectOld: kit, ObjectNew: changed}); got != c.pass {
			t.Errorf("a change of %s passes: %v, want %v", name, got, c.pass)
		}
	}
}
