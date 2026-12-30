package chartupgrade

// Deployment organizations of products/catalyst/chart, over the release that
// did not state a strategy. The API server had filled in the default there
// (RollingUpdate, 25%/25%). Flux upgrades with server-side apply where the
// release was installed so, and a server-side apply takes nothing away that its
// manager did not apply before: a manifest that only says Recreate leaves the
// defaulted rollingUpdate in the object, and the API server forbids that pair.
// The Helm 3 patch of model.go does not show it (its Go type says retainKeys),
// so this case merges with the code the API server merges with: the field
// manager of k8s.io/apimachinery over the schema of client-go.
//
// No API server runs here: the merge is the server's, the two rules of its
// validation that a strategy can break are written down in strategyErrors.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/managedfields"
	"k8s.io/apimachinery/pkg/util/managedfields/managedfieldstest"
	"k8s.io/client-go/applyconfigurations"
)

const (
	organizationsChart = "products/catalyst/chart"
	organizationsKey   = "Deployment/organizations"
	// The release before the chart stated a strategy.
	organizationsBefore = "1.4.2832"
	// The field manager of Flux's helm-controller.
	fluxManager = "helm-controller"
)

func TestOrganizationsAppliesOverTheDefaultStrategy(t *testing.T) {
	root := needTools(t)
	next := withDependencies(t, chartUnderTest(root, organizationsChart))
	before := extract(t, root, organizationsChart, releaseCommit(t, root, organizationsChart, organizationsBefore))
	// The library chart is a path of this repository, so the extracted chart
	// takes the one that was built for the chart under test.
	copyCharts(t, next, before)
	values := []string{
		"--set", "global.sovereignFQDN=example.com",
		"--set", "ingress.marketplace.enabled=true",
		"--set", "ingress.hosts.marketplace.host=marketplace.example.com",
		"--show-only", "templates/org-services/organization.yaml",
	}
	old, ok := render(t, before, "catalyst-platform", values)[organizationsKey]
	if !ok {
		t.Fatalf("release %s holds no %s", organizationsBefore, organizationsKey)
	}
	if s := deploymentOf(t, old.JSON).Spec.Strategy; !reflect.DeepEqual(s, appsv1.DeploymentStrategy{}) {
		t.Fatalf("release %s states a strategy (%+v): this case is about one that does not", organizationsBefore, s)
	}
	want, ok := render(t, next, "catalyst-platform", values)[organizationsKey]
	if !ok {
		t.Fatalf("the chart under test renders no %s", organizationsKey)
	}

	fm := managedfieldstest.NewFakeFieldManager(applyconfigurations.NewTypeConverter(kinds), old.GVK)
	for name, live := range map[string]*unstructured.Unstructured{
		"installed by server-side apply":   defaulted(t, applyOver(t, fm, empty(old), old.JSON)),
		"installed by Helm's own requests": createdBy(t, fm, old, "helm"),
	} {
		t.Run(name, func(t *testing.T) {
			got := deploymentOf(t, raw(t, applyOver(t, fm, live, want.JSON)))
			if errs := strategyErrors(got.Spec.Strategy); len(errs) != 0 {
				t.Fatalf("the API server refuses the upgrade: %s", strings.Join(errs, ", "))
			}
			zero, one := intstr.FromInt32(0), intstr.FromInt32(1)
			wanted := appsv1.DeploymentStrategy{
				Type:          appsv1.RollingUpdateDeploymentStrategyType,
				RollingUpdate: &appsv1.RollingUpdateDeployment{MaxSurge: &zero, MaxUnavailable: &one},
			}
			if !reflect.DeepEqual(got.Spec.Strategy, wanted) {
				t.Errorf("the strategy after the upgrade is %+v, want RollingUpdate with maxSurge 0 and maxUnavailable 1", got.Spec.Strategy)
			}
			if got.Spec.Replicas == nil || *got.Spec.Replicas != 1 {
				t.Errorf("the replicas after the upgrade are %v, want 1", got.Spec.Replicas)
			}

			// The same merge refuses what this case is here for, so it can fail.
			for what, strategy := range map[string]map[string]any{
				"Recreate alone":                     {"type": "Recreate"},
				"Recreate with a null rollingUpdate": {"type": "Recreate", "rollingUpdate": nil},
			} {
				broken := &unstructured.Unstructured{}
				if err := json.Unmarshal(want.JSON, &broken.Object); err != nil {
					t.Fatal(err)
				}
				if err := unstructured.SetNestedField(broken.Object, strategy, "spec", "strategy"); err != nil {
					t.Fatal(err)
				}
				after := deploymentOf(t, raw(t, applyOver(t, fm, live, raw(t, broken))))
				if len(strategyErrors(after.Spec.Strategy)) == 0 {
					t.Errorf("%s over the default strategy counts as valid (%+v)", what, after.Spec.Strategy)
				}
			}
		})
	}
}

// strategyErrors are the errors of the API server's validation of a
// Deployment's strategy (k8s.io/kubernetes pkg/apis/apps/validation,
// ValidateDeploymentStrategy) that this chart can meet.
func strategyErrors(s appsv1.DeploymentStrategy) []string {
	var errs []string
	r := s.RollingUpdate
	switch {
	case s.Type == appsv1.RecreateDeploymentStrategyType && r != nil:
		errs = append(errs, "spec.strategy.rollingUpdate: Forbidden: may not be specified when strategy `type` is 'Recreate'")
	case s.Type == appsv1.RollingUpdateDeploymentStrategyType && r == nil:
		errs = append(errs, "spec.strategy.rollingUpdate: Required value")
	case r != nil && isZero(r.MaxSurge) && isZero(r.MaxUnavailable):
		errs = append(errs, "spec.strategy.rollingUpdate.maxUnavailable: Invalid value: may not be 0 when `maxSurge` is 0")
	}
	return errs
}

func isZero(v *intstr.IntOrString) bool {
	return v == nil || v.String() == "0" || v.String() == "0%"
}

// applyOver is a server-side apply of helm-controller, which forces.
func applyOver(t *testing.T, fm *managedfields.FieldManager, live *unstructured.Unstructured, config []byte) *unstructured.Unstructured {
	t.Helper()
	c := &unstructured.Unstructured{}
	if err := json.Unmarshal(config, &c.Object); err != nil {
		t.Fatal(err)
	}
	// Apply works on what it is given: the live object is used again.
	out, err := fm.Apply(live.DeepCopy(), c, fluxManager, true)
	if err != nil {
		t.Fatalf("server-side apply: %v", err)
	}
	return asUnstructured(t, out)
}

// createdBy is the object a plain create request leaves: the fields the API
// server fills in belong to the manager of the request.
func createdBy(t *testing.T, fm *managedfields.FieldManager, o Object, manager string) *unstructured.Unstructured {
	t.Helper()
	u := &unstructured.Unstructured{}
	if err := json.Unmarshal(o.JSON, &u.Object); err != nil {
		t.Fatal(err)
	}
	out, err := fm.Update(empty(o), defaulted(t, u), manager)
	if err != nil {
		t.Fatal(err)
	}
	return asUnstructured(t, out)
}

// defaulted fills in the strategy as the API server does (SetDefaults_Deployment).
func defaulted(t *testing.T, u *unstructured.Unstructured) *unstructured.Unstructured {
	t.Helper()
	if err := unstructured.SetNestedField(u.Object, map[string]any{
		"type":          "RollingUpdate",
		"rollingUpdate": map[string]any{"maxSurge": "25%", "maxUnavailable": "25%"},
	}, "spec", "strategy"); err != nil {
		t.Fatal(err)
	}
	return u
}

func empty(o Object) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{}}
	u.SetGroupVersionKind(o.GVK)
	return u
}

func asUnstructured(t *testing.T, o runtime.Object) *unstructured.Unstructured {
	t.Helper()
	m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(o)
	if err != nil {
		t.Fatal(err)
	}
	u := &unstructured.Unstructured{Object: m}
	if a, err := meta.Accessor(u); err != nil || len(a.GetManagedFields()) == 0 {
		t.Fatalf("the merged object names no field manager (%v)", err)
	}
	return u
}

func raw(t *testing.T, u *unstructured.Unstructured) []byte {
	t.Helper()
	b, err := json.Marshal(u.Object)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func deploymentOf(t *testing.T, b []byte) appsv1.Deployment {
	t.Helper()
	var d appsv1.Deployment
	if err := json.Unmarshal(b, &d); err != nil {
		t.Fatal(err)
	}
	return d
}

// copyCharts gives the chart to the dependencies built for the chart from.
func copyCharts(t *testing.T, from, to string) {
	t.Helper()
	built, err := filepath.Glob(filepath.Join(from, "charts", "*.tgz"))
	if err != nil || len(built) == 0 {
		t.Fatalf("%s holds no built dependency (%v)", from, err)
	}
	for _, f := range built {
		b, err := os.ReadFile(f) // #nosec G304 -- a chart this test built
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(to, "charts"), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(to, "charts", filepath.Base(f)), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}
