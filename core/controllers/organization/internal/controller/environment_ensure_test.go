// environment_ensure_test.go — the organization-controller writes no
// Environment (CTL-182, ADR-0039): Environment objects have one writer, Flux,
// which applies the files catalyst-api commits. The controller only reports
// the readiness of the Org's vCluster in its condition Ready, which
// catalyst-api reads to commit the Org's Environment.
package controller

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	orgapi "github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
)

// environmentGVK is the cluster-scoped Environment kind. makeReconciler
// registers it in the fake client's scheme, so that an Environment any
// reconcile wrote would be stored there and listed by the test below.
var environmentGVK = schema.GroupVersionKind{Group: "catalyst.openova.io", Version: "v1", Kind: "Environment"}

// TestReconcile_ReadyVClusterWritesNoEnvironment: an Org whose vCluster
// HelmRelease is Ready reconciles to Ready=True (the state in which
// catalyst-api commits its Environment), and the reconcile leaves the
// cluster without any Environment.
func TestReconcile_ReadyVClusterWritesNoEnvironment(t *testing.T) {
	t.Parallel()
	org := sampleOrg()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "acme"}}
	r, _, _ := makeReconciler(t, org, ns, readyVClusterHR("acme"),
		boundaryLimitRange("acme"), boundaryResourceQuota("acme"), platformResourceQuota("acme"))

	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "acme"}}); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	var got orgapi.Organization
	if err := r.Get(context.Background(), client.ObjectKey{Name: "acme"}, &got); err != nil {
		t.Fatalf("get the Organization: %v", err)
	}
	if len(got.Status.Conditions) == 0 || got.Status.Conditions[0].Type != "Ready" || got.Status.Conditions[0].Status != "True" {
		t.Fatalf("conditions %+v; want Ready=True once the vCluster HelmRelease is Ready", got.Status.Conditions)
	}
	envs := &unstructured.UnstructuredList{}
	envs.SetGroupVersionKind(environmentGVK.GroupVersion().WithKind(environmentGVK.Kind + "List"))
	if err := r.List(context.Background(), envs); err != nil {
		t.Fatalf("list Environments: %v", err)
	}
	if n := len(envs.Items); n != 0 {
		t.Fatalf("the reconcile wrote %d Environment(s), first %s; want none", n, envs.Items[0].GetName())
	}
}
