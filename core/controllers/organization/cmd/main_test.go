package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

// The manager's client gets a Secret with one GET by name and never lists or
// watches Secrets: the program's Roles allow get only, and a cached read would
// need list and watch over the whole cluster.
func TestManagerOptions_ASecretIsReadByOneGet(t *testing.T) {
	var mu sync.Mutex
	var requests []string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, r.Method+" "+r.URL.RequestURI())
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"apiVersion":"v1","kind":"Secret","metadata":{"namespace":"flux-system","name":"gitea-webhook-token"}}`))
	}))
	defer api.Close()

	options, err := managerOptions()
	if err != nil {
		t.Fatal(err)
	}
	options.Metrics = metricsserver.Options{BindAddress: "0"}
	options.MapperProvider = func(*rest.Config, *http.Client) (meta.RESTMapper, error) {
		m := meta.NewDefaultRESTMapper(nil)
		m.Add(corev1.SchemeGroupVersion.WithKind("Secret"), meta.RESTScopeNamespace)
		m.Add(corev1.SchemeGroupVersion.WithKind("ConfigMap"), meta.RESTScopeNamespace)
		return m, nil
	}
	mgr, err := ctrl.NewManager(&rest.Config{Host: api.URL}, options)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	key := client.ObjectKey{Namespace: "flux-system", Name: "gitea-webhook-token"}
	if err := mgr.GetClient().Get(ctx, key, &corev1.Secret{}); err != nil {
		t.Fatalf("get of a Secret through the manager's client: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if want := []string{"GET /api/v1/namespaces/flux-system/secrets/gitea-webhook-token"}; !slices.Equal(requests, want) {
		t.Errorf("the client asked %v, want %v", requests, want)
	}
}
