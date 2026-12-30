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
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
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
	rt, err := r.readAgentRuntime(ctx)
	if err != nil || rt.inputs == nil || rt.inputs.ChartVersion != version || rt.inputs.SourceName != source || rt.inputs.SourceNamespace != "flux-system" {
		t.Fatalf("read %+v %v, the kit pins %s from %s", rt, err, version, source)
	}
}

// The condition is what Flux reports of the Organization's release, for its
// current specification and in the installation's version, never an assumption.
func TestAgentRuntimeReadyIsReadBack(t *testing.T) {
	kit := kitKagentRelease(t)
	version := chartVersionOf(kit)
	release := func(v string, generation, observed int64, status string) *unstructured.Unstructured {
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
		r, _ := runtimeReconciler(t, kit.DeepCopy(), c.hr)
		if _, err := r.Reconcile(context.Background(), acmeRequest); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := runtimeCondOf(t, r); got.Status != c.status || got.Reason != c.reason || !strings.Contains(got.Message, c.words) {
			t.Errorf("%s: %+v, want %s %s", name, got, c.status, c.reason)
		}
	}
}

// runtimeReadFails fails the read of one HelmRelease and passes every other.
type runtimeReadFails struct {
	client.Reader
	key client.ObjectKey
}

func (f runtimeReadFails) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if key == f.key && obj.GetObjectKind().GroupVersionKind() == helmReleaseGVK {
		return errors.New("the API server does not answer")
	}
	return f.Reader.Get(ctx, key, obj, opts...)
}

// A read that failed is neither an absent platform nor a ready runtime.
func TestAgentRuntimeFailedReads(t *testing.T) {
	ctx := context.Background()
	r, gs := runtimeReconciler(t, kitKagentRelease(t))
	r.PodReader = runtimeReadFails{r.Client, client.ObjectKey{Namespace: kitKagentNamespace, Name: kitKagentName}}
	if _, err := r.Reconcile(ctx, acmeRequest); err == nil {
		t.Error("the failed read of the platform's release is not returned for a retry")
	}
	if _, written := gs.files[runtimeRepoFile]; written {
		t.Error("a runtime of an unknown version is written")
	}

	r, _ = runtimeReconciler(t, kitKagentRelease(t))
	r.PodReader = runtimeReadFails{r.Client, client.ObjectKey{Namespace: "acme", Name: gitops.AgentRuntimeChart}}
	if _, err := r.Reconcile(ctx, acmeRequest); err == nil {
		t.Error("the failed readback is not returned for a retry")
	}
	if c := runtimeCondOf(t, r); c.Status != "Unknown" || c.Reason != agentRuntimeReadbackFailed {
		t.Errorf("failed readback: %+v", c)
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
