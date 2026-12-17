package routes

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/audit"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/adoption"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/apis/v1alpha1"
)

const adBase = "/api/v1/sovereigns/alpha/machines/catalyst-infra/"

// adBody is an adopt body naming the Blueprint bp.
func adBody(bp string) string {
	return `{"organization":"acme","environment":"acme-prod","region":"me-east-215-a","image":"ubuntu-24.04","blueprint":"` + bp + `","blueprintVersion":"1.2.0"}`
}

// adPromote is a promote body naming the Application name of acme.
func adPromote(name string) string {
	return `{"organization":"acme","name":"` + name + `"}`
}

// adCache is an intent.ObjectCache over a map keyed kind/namespace/name.
type adCache map[string]*unstructured.Unstructured

func (c adCache) Get(_, kind, namespace, name string) *unstructured.Unstructured {
	return c[kind+"/"+namespace+"/"+name]
}

func (c adCache) Watch(string, string) (<-chan intent.CacheEvent, func()) { return nil, func() {} }

// adObj is a cached object with the spec field at path set to value.
func adObj(value any, path ...string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{}}
	_ = unstructured.SetNestedField(u.Object, value, append([]string{"spec"}, path...)...)
	return u
}

// adMachine is a Machine of a cloud account with the observed shape.
func adMachine(name, ownership string, annotations map[string]any) *unstructured.Unstructured {
	u := prObj("Machine", "catalyst-infra", name, nil,
		map[string]any{"class": v1alpha1.ClassVirtualMachine, "externalId": "id-" + name},
		map[string]any{"phase": v1alpha1.PhaseActive, "ownership": ownership, "primaryAddress": "10.0.4.12", "shape": map[string]any{"flavor": "s6.large.2"}})
	if annotations != nil {
		u.Object["metadata"].(map[string]any)["annotations"] = annotations
	}
	return u
}

// adWorkspace is the Workspace composed for the VirtualMachine app, with the
// last plan of its annotation.
func adWorkspace(name, app, plan string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "opentofu.m.upbound.io/v1beta1", "kind": "Workspace",
		"metadata": map[string]any{
			"namespace": "acme", "name": name,
			"labels":      map[string]any{"crossplane.io/composite": app},
			"annotations": map[string]any{adoption.AnnotationLastPlan: plan},
		},
	}}
}

type adFix struct {
	rt                   *Adoption
	dyn                  *dynamicfake.FakeDynamicClient
	h                    http.Handler
	committed            *unstructured.Unstructured
	promoted, promotedID string
}

func adNew() *adFix {
	adopted := map[string]any{v1alpha1.AnnotationAdopted: "true"}
	machines := []*unstructured.Unstructured{
		adMachine("free", v1alpha1.OwnershipUnmanaged, nil),
		adMachine("declared", "declared", nil),
		adMachine("marked", v1alpha1.OwnershipUnmanaged, adopted),
		adMachine("web-1", v1alpha1.OwnershipAdopted, adopted),
		adMachine("web-2", v1alpha1.OwnershipAdopted, adopted),
	}
	props := map[string]any{adoption.ParamCloudID: map[string]any{"type": "string"}, adoption.ParamObserveOnly: map[string]any{"type": "boolean"}}
	deps := intent.Deps{Cache: adCache{
		"blueprint//bp-virtual-machine": adObj(props, "configSchema", "properties"),
		"blueprint//bp-plain":           adObj(map[string]any{"flavor": map[string]any{"type": "string"}}, "configSchema", "properties"),
		"application/acme/web-1":        adObj("id-web-1", "parameters", adoption.ParamCloudID),
		"application/acme/web-2":        adObj("id-web-2", "parameters", adoption.ParamCloudID),
	}}
	objs := []runtime.Object{adWorkspace("web-1-ws", "web-1", "add=0 change=1 destroy=0"), adWorkspace("web-2-ws", "web-2", "add=0 change=0 destroy=0")}
	for _, m := range machines {
		objs = append(objs, m.DeepCopy())
	}
	f := &adFix{}
	f.dyn = dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{workspaceGVR: "WorkspaceList", v1alpha1.GroupVersion.WithResource("machines"): "MachineList"}, objs...)
	f.rt = &Adoption{
		Runs: &Runs{
			Bus:      audit.NewBus(audit.BusConfig{Publisher: &prRecorder{}}),
			Clusters: func() []string { return []string{"alpha"} },
			List: func(_, kind string) ([]*unstructured.Unstructured, error) {
				if kind != k8scache.KindMachine {
					return nil, errors.New("the kind is not served")
				}
				return machines, nil
			},
			Synced:  func(_, _ string) bool { return true },
			Dynamic: func(string) (dynamic.Interface, error) { return f.dyn, nil },
			Now:     func() time.Time { return prNow },
		},
		Ready: func(context.Context, string) (intent.Deps, error) { return deps, nil },
		Commit: func(_ context.Context, _ intent.Deps, _ string, obj *unstructured.Unstructured, _ string) (intent.Outcome, error) {
			f.committed = obj
			return intent.Outcome{}, nil
		},
		Promote: func(_ context.Context, _ intent.Deps, _, name, cloudID, _ string) (intent.Outcome, error) {
			f.promoted, f.promotedID = name, cloudID
			return intent.Outcome{}, nil
		},
	}
	router := chi.NewRouter()
	router.Post("/api/v1/sovereigns/{id}/machines/{namespace}/{name}/adopt", f.rt.adopt)
	router.Post("/api/v1/sovereigns/{id}/machines/{namespace}/{name}/adopt/promote", f.rt.promote)
	f.h = router
	return f
}

func (f *adFix) do(t *testing.T, path, body string) (int, string) {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	r = r.WithContext(context.WithValue(r.Context(), auth.ClaimsKey, &auth.Claims{Tier: "owner", Email: prOwner}))
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, r)
	return w.Code, w.Body.String()
}

// clusterUnwritten fails when a request wrote any object of the cluster:
// adoption commits to the intent and never writes the Machine.
func (f *adFix) clusterUnwritten(t *testing.T) {
	t.Helper()
	for _, a := range f.dyn.Actions() {
		if v := a.GetVerb(); v != "get" && v != "list" && v != "watch" {
			t.Fatalf("the request wrote the cluster: %s %s", v, a.GetResource().Resource)
		}
	}
}

func TestAdoptRefusals(t *testing.T) {
	for _, tc := range []struct {
		name, path, body string
		status           int
		code             string
	}{
		{"an absent machine is not found", adBase + "absent/adopt", adBody("bp-virtual-machine"), http.StatusNotFound, "machine-not-found"},
		{"an absent machine is not promoted", adBase + "absent/adopt/promote", adPromote("web-2"), http.StatusNotFound, "machine-not-found"},
		{"a declared machine is not adopted", adBase + "declared/adopt", adBody("bp-virtual-machine"), http.StatusConflict, "not-unmanaged"},
		{"a machine marked adopted is not adopted again", adBase + "marked/adopt", adBody("bp-virtual-machine"), http.StatusConflict, "not-unmanaged"},
		{"an adopted machine is not adopted again", adBase + "web-1/adopt", adBody("bp-virtual-machine"), http.StatusConflict, "not-unmanaged"},
		{"a Blueprint that declares no adoption values does not adopt", adBase + "free/adopt", adBody("bp-plain"), http.StatusUnprocessableEntity, "invalid-adoption"},
		{"a Blueprint absent from the catalog does not adopt", adBase + "free/adopt", adBody("bp-absent"), http.StatusUnprocessableEntity, "invalid-adoption"},
		{"a promotion names its Application", adBase + "web-2/adopt/promote", `{"organization":"acme"}`, http.StatusBadRequest, "invalid-body"},
		{"an unadopted machine is not promoted", adBase + "free/adopt/promote", adPromote("free"), http.StatusConflict, "not-adopted"},
		{"an Application adopting another machine is not promoted", adBase + "web-1/adopt/promote", adPromote("web-2"), http.StatusConflict, "not-adopted"},
		{"a plan with changes is not promoted", adBase + "web-1/adopt/promote", adPromote("web-1"), http.StatusConflict, "plan-has-changes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := adNew()
			status, body := f.do(t, tc.path, tc.body)
			if status != tc.status || !strings.Contains(body, `"`+tc.code+`"`) {
				t.Fatalf("got %d %s, want %d %s", status, body, tc.status, tc.code)
			}
			if f.committed != nil || f.promoted != "" {
				t.Fatalf("a refused request wrote the intent")
			}
			f.clusterUnwritten(t)
		})
	}
}

func TestAdoptCommitsTheObservedShapeAndLeavesTheMachine(t *testing.T) {
	f := adNew()
	status, body := f.do(t, adBase+"free/adopt", adBody("bp-virtual-machine"))
	if status/100 != 2 || f.committed == nil {
		t.Fatalf("got %d %s, want the Application committed", status, body)
	}
	params, _, _ := unstructured.NestedMap(f.committed.Object, "spec", "parameters")
	if params[adoption.ParamCloudID] != "id-free" || params[adoption.ParamObserveOnly] != true || params["flavor"] != "s6.large.2" {
		t.Fatalf("the committed parameters are %v", params)
	}
	if bp, _, _ := unstructured.NestedString(f.committed.Object, "spec", "blueprintRef", "name"); bp != "bp-virtual-machine" {
		t.Fatalf("the committed Blueprint is %q", bp)
	}
	f.clusterUnwritten(t)
}

func TestAdoptPromotesAZeroChangePlan(t *testing.T) {
	f := adNew()
	status, body := f.do(t, adBase+"web-2/adopt/promote", adPromote("web-2"))
	if status/100 != 2 || f.promoted != "web-2" || f.promotedID != "id-web-2" {
		t.Fatalf("got %d %s promoted %q %q, want web-2 promoted for id-web-2", status, body, f.promoted, f.promotedID)
	}
	f.clusterUnwritten(t)
}

func TestAdoptAnswersTheIntentRefusal(t *testing.T) {
	f := adNew()
	f.rt.Ready = func(context.Context, string) (intent.Deps, error) { return intent.Deps{}, intent.ErrNotConfigured }
	if status, body := f.do(t, adBase+"free/adopt", adBody("bp-virtual-machine")); status != http.StatusServiceUnavailable || f.committed != nil {
		t.Fatalf("got %d %s, want 503 and nothing committed", status, body)
	}
	if status, body := f.do(t, adBase+"web-2/adopt/promote", adPromote("web-2")); status != http.StatusServiceUnavailable || f.promoted != "" {
		t.Fatalf("got %d %s, want 503 and nothing promoted", status, body)
	}
}
