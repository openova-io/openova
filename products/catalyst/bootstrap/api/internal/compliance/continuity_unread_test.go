// continuity_unread_test.go — the Resilience route on a Sovereign that does
// not serve the Continuum definition (CMP-113).
//
// The Continuum definition ships with bp-continuum; a Sovereign without it
// does not serve the kind, and the cache registers it as optional: no
// informer, and a List that answers an error. The route then names the kind
// in continuityUnread and lists no row; it never reads an empty list as "no
// Continuum governs". The test reads the kind through a real k8scache
// Factory, so it fails when the kind loses Optional: true in DefaultKinds
// (the List then answers an empty list) and when the route turns the error
// into an empty answer.
package compliance

import (
	"io"
	"log/slog"
	"net/http"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kfake "k8s.io/client-go/kubernetes/fake"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// continuumThroughCache answers the kind continuum from a k8scache Factory
// holding the cluster c, and every other kind from the kindStore.
type continuumThroughCache struct {
	kindStore
	cache *k8scache.Factory
}

func (s continuumThroughCache) List(cluster, kind string, sel labels.Selector) ([]*unstructured.Unstructured, time.Duration, error) {
	if kind == "continuum" {
		return s.cache.List(cluster, kind, sel)
	}
	return s.kindStore.List(cluster, kind, sel)
}

// continuumCache builds a Factory whose registry holds the Continuum kind of
// DefaultKinds, on the cluster c whose discovery serves the given lists.
func continuumCache(t *testing.T, served []*metav1.APIResourceList) *k8scache.Factory {
	t.Helper()
	r := k8scache.NewRegistry()
	for _, k := range k8scache.DefaultKinds {
		if k.Name == "continuum" {
			if err := r.Add(k); err != nil {
				t.Fatalf("registry: %v", err)
			}
		}
	}
	core := kfake.NewSimpleClientset()
	core.Resources = served
	f, err := k8scache.NewFactory(k8scache.Config{
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		Registry: r,
		Clusters: []k8scache.ClusterRef{{ID: "c", DynamicClient: dynamicfake.NewSimpleDynamicClient(runtime.NewScheme()), CoreClient: core}},
	})
	if err != nil {
		t.Fatalf("NewFactory: %v", err)
	}
	t.Cleanup(f.Stop)
	return f
}

func TestResilienceRouteContinuumDefinitionNotServed(t *testing.T) {
	groups := func(body map[string]any) string {
		return pick([]any{body["summary"]}, "continuums", "groups", "groupsHealthy", "groupsFailing", "continuityUnread", "unread")[0]
	}
	unserved := continuumCache(t, []*metav1.APIResourceList{
		{GroupVersion: "dr.openova.io/v1", APIResources: []metav1.APIResource{{Name: "cnpgpairs", Namespaced: true, Kind: "CNPGPair"}}},
	})
	rm := resilienceFixture(t, continuumThroughCache{kindStore: backupStore(), cache: unserved})
	for _, path := range []string{"/resilience?view=continuity", "/resilience?view=schedules", "/resilience?view=continuity&scope=namespace&scopeId=c%2Facme"} {
		code, body := serve(t, rm, path)
		if code != http.StatusOK || groups(body) != `0|0|0|0|["continuum"]|[]` {
			t.Errorf("%s without the Continuum definition: HTTP %d, summary %s; want the kind continuum named in continuityUnread", path, code, groups(body))
		}
		if path != "/resilience?view=schedules" && len(body["items"].([]any)) != 0 {
			t.Errorf("%s without the Continuum definition: items %v, want none", path, body["items"])
		}
	}

	// The definition served and no Continuum: nothing unread, no row.
	served := continuumCache(t, []*metav1.APIResourceList{
		{GroupVersion: "dr.openova.io/v1", APIResources: []metav1.APIResource{{Name: "continuums", Namespaced: true, Kind: "Continuum"}}},
	})
	code, body := serve(t, resilienceFixture(t, continuumThroughCache{kindStore: backupStore(), cache: served}), "/resilience?view=continuity")
	if code != http.StatusOK || len(body["items"].([]any)) != 0 || groups(body) != "0|0|0|0|[]|[]" {
		t.Errorf("the definition served, no Continuum: HTTP %d, items %v, summary %s; want no row and nothing unread", code, body["items"], groups(body))
	}
}
