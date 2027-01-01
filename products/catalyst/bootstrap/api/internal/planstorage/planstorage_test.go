package planstorage

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
)

func object(gvk schema.GroupVersionKind, name string, body map[string]any) *unstructured.Unstructured {
	o := &unstructured.Unstructured{Object: body}
	o.SetGroupVersionKind(gvk)
	o.SetNamespace("acme")
	o.SetName(name)
	return o
}

func quota(hard, used string) *unstructured.Unstructured {
	body := map[string]any{"spec": map[string]any{"hard": map[string]any{"requests.storage": hard}}}
	if used != "" {
		body["status"] = map[string]any{"used": map[string]any{"requests.storage": used}}
	}
	return object(schema.GroupVersionKind{Version: "v1", Kind: "ResourceQuota"}, QuotaName, body)
}

// database is the Cluster of release with one claim per size.
func database(release string, marked bool, sizes ...string) []runtime.Object {
	spec := map[string]any{}
	if marked {
		spec["inheritedMetadata"] = map[string]any{"labels": map[string]any{platformStandbys: "true"}}
	}
	c := object(schema.GroupVersionKind{Group: "postgresql.cnpg.io", Version: "v1", Kind: "Cluster"}, release+"-db", map[string]any{"spec": spec})
	c.SetLabels(map[string]string{"app.kubernetes.io/instance": release})
	out := []runtime.Object{c}
	for i, size := range sizes {
		p := object(schema.GroupVersionKind{Version: "v1", Kind: "PersistentVolumeClaim"}, fmt.Sprintf("%s-db-%d", release, i+1),
			map[string]any{"spec": map[string]any{"resources": map[string]any{"requests": map[string]any{"storage": size}}}})
		p.SetLabels(map[string]string{"cnpg.io/cluster": release + "-db"})
		out = append(out, p)
	}
	return out
}

func live(releases ...string) *unstructured.Unstructured {
	rows := []any{}
	for _, r := range releases {
		rows = append(rows, map[string]any{"hr": r, "region": "a"})
	}
	return &unstructured.Unstructured{Object: map[string]any{"status": map[string]any{"perCluster": rows}}}
}

func website(size string, instances any) map[string]any {
	cluster := map[string]any{}
	if size != "" {
		cluster["storageSize"] = size
	}
	if instances != nil {
		cluster["instances"] = instances
	}
	return map[string]any{"database": map[string]any{"cluster": cluster}}
}

func fakeClient(objs ...runtime.Object) *dynamicfake.FakeDynamicClient {
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		clusterGVR: "ClusterList", claimGVR: "PersistentVolumeClaimList", quotaGVR: "ResourceQuotaList",
	}, objs...)
}

func TestCheck(t *testing.T) {
	// Plan S in one region: 84Gi, of which the platform and the default
	// website take 59Gi: 25Gi left.
	s := quota("84Gi", "59Gi")
	shop := database("shop-a", false, "10Gi")
	pair := database("shop-a", true, "10Gi", "10Gi", "10Gi")
	with := func(q *unstructured.Unstructured, lists ...[]runtime.Object) []runtime.Object {
		out := []runtime.Object{q}
		for _, l := range lists {
			out = append(out, l...)
		}
		return out
	}
	for name, c := range map[string]struct {
		objs    []runtime.Object
		regions int
		params  map[string]any
		live    *unstructured.Unstructured
		refusal string // "" = it fits
	}{
		"a new website at its defaults":                    {with(s), 1, nil, nil, ""},
		"a new website that fills the plan":                {with(s), 1, website("25Gi", nil), nil, ""},
		"a new website one step above":                     {with(s), 1, website("26Gi", nil), nil, "needs 26Gi more storage and your plan has 25Gi left"},
		"each copy of a new website counts":                {with(s), 1, website("10Gi", float64(3)), nil, "needs 30Gi more storage and your plan has 25Gi left"},
		"a new website with the plan used up":              {with(quota("84Gi", "84Gi")), 1, nil, nil, "needs 10Gi more storage and your plan has 0 left"},
		"10Gi to 40Gi on plan S":                           {with(s, shop), 1, website("40Gi", nil), live("shop-a"), "needs 30Gi more storage and your plan has 25Gi left"},
		"10Gi to 35Gi on plan S":                           {with(s, shop), 1, website("35Gi", nil), live("shop-a"), ""},
		"one copy to three":                                {with(s, shop), 1, website("10Gi", int64(3)), live("shop-a"), ""},
		"one copy to four":                                 {with(s, shop), 1, website("10Gi", int64(4)), live("shop-a"), "needs 30Gi more"},
		"another setting with the plan used up":            {with(quota("84Gi", "90Gi"), shop), 1, website("10Gi", nil), live("shop-a"), ""},
		"what another Application holds is not counted":    {with(s, shop, database("shop-a-two", false, "90Gi")), 1, website("40Gi", nil), live("shop-a"), "needs 30Gi more"},
		"an order that never fitted is not held":           {with(s, shop), 1, website("41Gi", nil), live("shop-a"), "needs 31Gi more"},
		"two regions: the platform's copies are free":      {with(s, pair), 2, website("20Gi", nil), live("shop-a"), ""},
		"two regions: a new website counts once":           {with(s), 2, website("25Gi", int64(2)), nil, ""},
		"two regions: too large":                           {with(s, pair), 2, website("40Gi", nil), live("shop-a"), "needs 30Gi more"},
		"two regions: the copies held are not the plan's":  {with(s, pair), 2, website("36Gi", nil), live("shop-a"), "needs 26Gi more"},
		"two regions: three copies ordered are three":      {with(s), 2, website("10Gi", int64(3)), nil, "needs 30Gi more"},
		"a release of the other region holds nothing here": {with(s, shop), 2, website("36Gi", nil), live("shop-b", "shop-a", "shop-a"), "needs 26Gi more"},
		"no quota": {shop, 1, website("250Gi", int64(5)), live("shop-a"), ""},
	} {
		r := Check(context.Background(), fakeClient(c.objs...), Change{Namespace: "acme", Blueprint: "bp-wordpress-tenant", Regions: c.regions, Parameters: c.params, Live: c.live})
		switch {
		case c.refusal == "" && r != nil:
			t.Errorf("%s: refused: %s", name, r.Detail)
		case c.refusal != "" && (r == nil || r.Status != http.StatusBadRequest || r.Code != "plan-storage-exceeded" || !strings.Contains(r.Detail, c.refusal)):
			t.Errorf("%s: %+v, want %q", name, r, c.refusal)
		}
	}
	if r := Check(context.Background(), fakeClient(quota("1Gi", "1Gi")), Change{Namespace: "acme", Blueprint: "bp-other", Parameters: website("250Gi", nil)}); r != nil {
		t.Errorf("another Blueprint: %+v", r)
	}
	for _, p := range []map[string]any{website("much", nil), website("-5Gi", nil), website("10Gi", "many"), website("10Gi", float64(1e9))} {
		if r := Check(context.Background(), fakeClient(s), Change{Namespace: "acme", Blueprint: "bp-wordpress-tenant", Regions: 1, Parameters: p}); r == nil || r.Status != http.StatusBadRequest {
			t.Errorf("%v: %+v, want a refusal", p, r)
		}
	}
}

// What cannot be read is never taken for room.
func TestCheck_AFailedReadIsNoRoom(t *testing.T) {
	change := Change{Namespace: "acme", Blueprint: "bp-wordpress-tenant", Regions: 1, Live: live("shop-a")}
	unread := func(r *Refusal) bool {
		return r != nil && r.Status == http.StatusServiceUnavailable && r.Code == "plan-storage-unknown"
	}
	for _, res := range []string{"resourcequotas", "clusters", "persistentvolumeclaims"} {
		c := fakeClient(append(database("shop-a", false, "10Gi"), quota("84Gi", "59Gi"))...)
		c.PrependReactor("*", res, func(clienttesting.Action) (bool, runtime.Object, error) { return true, nil, errors.New("refused") })
		if r := Check(context.Background(), c, change); !unread(r) {
			t.Errorf("%s not readable: %+v", res, r)
		}
	}
	if r := Check(context.Background(), fakeClient(quota("84Gi", "")), change); !unread(r) {
		t.Errorf("a quota not counted yet: %+v", r)
	}
}
