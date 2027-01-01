package controller

import (
	"context"
	"errors"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openova-io/openova/core/controllers/organization/internal/gitops"
	"github.com/openova-io/openova/core/controllers/pkg/regions"
)

func websiteDatabase(ns, name, size string, instances int64, marked bool) *unstructured.Unstructured {
	c := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{
		"instances": instances, "storage": map[string]any{"size": size},
	}}}
	c.SetGroupVersionKind(cnpgClusterGVK)
	c.SetNamespace(ns)
	c.SetName(name)
	if marked {
		_ = unstructured.SetNestedStringMap(c.Object, map[string]string{platformStandbysLabel: "true"}, "spec", "inheritedMetadata", "labels")
	}
	return c
}

func TestPlatformStandbyStorage(t *testing.T) {
	synced := websiteDatabase("acme", "own", "100Gi", 3, true)
	synced.SetLabels(map[string]string{"vcluster.loft.sh/managed-by": "vcluster"})
	for name, c := range map[string]struct {
		objs []client.Object
		want string
	}{
		"no website":             {nil, "0"},
		"the default website":    {[]client.Object{websiteDatabase("acme", "a", "10Gi", 3, true)}, "20Gi"},
		"a larger website":       {[]client.Object{websiteDatabase("acme", "a", "20Gi", 3, true)}, "40Gi"},
		"a second website":       {[]client.Object{websiteDatabase("acme", "a", "10Gi", 3, true), websiteDatabase("acme", "b", "50Gi", 3, true)}, "120Gi"},
		"all copies ordered":     {[]client.Object{websiteDatabase("acme", "a", "20Gi", 3, false)}, "0"},
		"another Organization":   {[]client.Object{websiteDatabase("beta", "a", "20Gi", 3, true)}, "0"},
		"out of the vCluster":    {[]client.Object{synced}, "0"},
		"one instance, no copy":  {[]client.Object{websiteDatabase("acme", "a", "20Gi", 1, true)}, "0"},
		"not written, no copies": {[]client.Object{websiteDatabase("acme", "a", "20Gi", 0, true)}, "0"},
	} {
		r, _, _ := makeReconciler(t, c.objs...)
		sum, known, _, err := r.platformStandbyStorage(context.Background(), "acme")
		if err != nil || !known || sum.Cmp(resource.MustParse(c.want)) != 0 {
			t.Errorf("%s: %s, known %v, %v; want %s", name, sum.String(), known, err, c.want)
		}
	}
	r, _, _ := makeReconciler(t, websiteDatabase("acme", "a", "", 3, true))
	if _, _, _, err := r.platformStandbyStorage(context.Background(), "acme"); err == nil {
		t.Error("a database without a size was counted")
	}
}

// databaseListFails answers every list of the databases with err.
type databaseListFails struct {
	client.Reader
	err error
}

func (f databaseListFails) List(ctx context.Context, l client.ObjectList, opts ...client.ListOption) error {
	if u, ok := l.(*unstructured.UnstructuredList); ok && u.GroupVersionKind().Group == cnpgClusterGVK.Group {
		return f.err
	}
	return f.Reader.List(ctx, l, opts...)
}

func TestPlatformStandbyStorage_AListThatFails(t *testing.T) {
	live := &corev1.ResourceQuota{ObjectMeta: metav1.ObjectMeta{Namespace: "acme", Name: gitops.PlanStorageQuotaName},
		Spec: corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{"requests.storage": resource.MustParse("144Gi")}}}
	r, _, _ := makeReconciler(t, live)
	kind := schema.GroupResource{Group: cnpgClusterGVK.Group, Resource: "clusters"}

	r.PodReader = databaseListFails{r.Client, apierrors.NewForbidden(kind, "", errors.New("no role yet"))}
	if _, known, hard, err := r.platformStandbyStorage(context.Background(), "acme"); err != nil || known || hard["requests.storage"] != "144Gi" {
		t.Errorf("without the Role: known %v, live %v, %v; want the live figure", known, hard, err)
	}
	r.PodReader = databaseListFails{r.Client, &meta.NoKindMatchError{GroupKind: cnpgClusterGVK.GroupKind()}}
	if sum, known, _, err := r.platformStandbyStorage(context.Background(), "acme"); err != nil || !known || !sum.IsZero() {
		t.Errorf("without the database operator: %s, known %v, %v", sum.String(), known, err)
	}
	r.PodReader = databaseListFails{r.Client, errors.New("timeout")}
	if _, _, _, err := r.platformStandbyStorage(context.Background(), "acme"); err == nil {
		t.Error("a failed read passed as no copies")
	}
}

// The whole way: on a Sovereign of two regions the quota that Git gets holds
// the copies of every website; in one region the databases are not read.
func TestReconcile_PlanStorageHoldsTheCopiesOfEveryWebsite(t *testing.T) {
	for name, c := range map[string]struct {
		paired bool
		want   string
	}{
		// plan 25 + platform 28 + given 31, and the copies 2x20 + 2x10.
		"two regions": {true, `requests.storage: "144Gi"`},
		"one region":  {false, `requests.storage: "84Gi"`},
	} {
		org := sampleOrg()
		org.Spec.PlanSlug = "s"
		r, gs, _ := makeReconciler(t, org, websiteDatabase("acme", "a", "20Gi", 3, true), websiteDatabase("acme", "b", "10Gi", 3, true))
		if c.paired {
			r.Regions, r.RegionGit = testRegions, newFakeRegionGit()
		} else {
			r.Regions = regions.New(testRegionA)
			r.PodReader = databaseListFails{r.Client, errors.New("the databases were read")}
		}
		if _, err := reconcileAcmeOnce(r); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		f, _ := committedFile(gs, "acme/catalyst-tenant/vcluster/planstorage.yaml")
		if got := string(f.content); !strings.Contains(got, c.want) {
			t.Errorf("%s: the quota in Git does not say %s:\n%s", name, c.want, got)
		}
	}
}
