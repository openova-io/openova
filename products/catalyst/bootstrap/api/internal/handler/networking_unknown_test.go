package handler

import (
	"net/http"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// netWantReadFailed asks every networking route and expects an error answer.
func netWantReadFailed(t *testing.T, h *Handler, clusterID string) {
	t.Helper()
	for slug, fn := range map[string]http.HandlerFunc{
		"policies":    h.HandleNetworkingPolicies,
		"clustermesh": h.HandleNetworkingClusterMesh,
		"netbird":     h.HandleNetworkingNetBird,
		"hubble":      h.HandleNetworkingHubble,
	} {
		code, body := netGet(t, h, fn, clusterID, slug)
		if code != http.StatusServiceUnavailable || !contains(string(body), "networking-read-failed") {
			t.Errorf("%s without its source: got %d %s, want 503 networking-read-failed", slug, code, body)
		}
	}
}

func netRefuse(dyn *dynamicfake.FakeDynamicClient, verb, resource string) {
	dyn.PrependReactor(verb, resource, func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: resource}, "", nil)
	})
}

// The apiserver refuses every list: the informers stay empty without an error.
func TestHandleNetworking_ARefusedListIsAnError(t *testing.T) {
	dyn, core := netFixtureClients()
	netRefuse(dyn, "list", "*")
	r := k8scache.NewRegistry()
	for name, gvr := range map[string]schema.GroupVersionResource{
		"secret":        {Version: "v1", Resource: "secrets"},
		"daemonset":     {Group: "apps", Version: "v1", Resource: "daemonsets"},
		"deployment":    {Group: "apps", Version: "v1", Resource: "deployments"},
		"networkpolicy": {Group: "networking.k8s.io", Version: "v1", Resource: "networkpolicies"},
	} {
		_ = r.Add(k8scache.Kind{Name: name, GVR: gvr, Namespaced: true})
	}
	netWantReadFailed(t, netHandlerWithClients(t, "refused", r, dyn, core), "refused")
}

// The lists answer, the ConfigMap behind the peers and behind Hubble is refused.
func TestHandleNetworking_ARefusedConfigMapIsAnError(t *testing.T) {
	h := newNetHandlerWithCache(t, "test-sovereign")
	dyn, err := h.k8sCache.DynamicClientFor("test-sovereign")
	if err != nil {
		t.Fatal(err)
	}
	netRefuse(dyn.(*dynamicfake.FakeDynamicClient), "get", "configmaps")
	for slug, fn := range map[string]http.HandlerFunc{
		"clustermesh": h.HandleNetworkingClusterMesh,
		"hubble":      h.HandleNetworkingHubble,
	} {
		if code, body := netGet(t, h, fn, "test-sovereign", slug); code != http.StatusServiceUnavailable {
			t.Errorf("%s: got %d %s, want 503", slug, code, body)
		}
	}
}

// The mesh is configured in a Secret whose entries are not read: the number
// of peers is not known, and it is not 0.
func TestHandleNetworkingClusterMesh_PeersInASecretAreNotCountedAsNone(t *testing.T) {
	sec := mkUnstructured("v1", "Secret", "kube-system", "cilium-clustermesh", nil, nil)
	h := newNetHandlerWithCache(t, "test-sovereign", sec)
	code, body := netGet(t, h, h.HandleNetworkingClusterMesh, "test-sovereign", "clustermesh")
	if code != http.StatusOK || contains(string(body), `"total"`) {
		t.Errorf("got %d %s, want 200 without a total", code, body)
	}

	h = newNetHandlerWithCache(t, "test-sovereign")
	if _, body = netGet(t, h, h.HandleNetworkingClusterMesh, "test-sovereign", "clustermesh"); !contains(string(body), `"total":0`) {
		t.Errorf("a cluster that answered without any mesh object: got %s, want total 0", body)
	}
}

func netHandlerWithClients(t *testing.T, clusterID string, r *k8scache.Registry, dyn *dynamicfake.FakeDynamicClient, core *kfake.Clientset) *Handler {
	t.Helper()
	f, err := k8scache.NewFactory(k8scache.Config{
		Logger:   quietHandlerLogger(),
		Registry: r,
		Clusters: []k8scache.ClusterRef{{ID: clusterID, DynamicClient: dyn, CoreClient: core}},
	})
	if err != nil {
		t.Fatalf("NewFactory: %v", err)
	}
	if err := f.Start(t.Context()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(f.Stop)
	h := NewWithPDM(quietHandlerLogger(), &fakePDM{})
	h.SetK8sCache(f, k8scache.NewSARCache(), "X-Forwarded-User")
	return h
}
