package controller

import (
	"context"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	toolscache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache/informertest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllertest"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	orgapi "github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
	"github.com/openova-io/openova/core/controllers/organization/internal/sourcehandover"
	"github.com/openova-io/openova/core/controllers/pkg/offer"
	"github.com/openova-io/openova/core/controllers/pkg/upstreamwatch/upstreamwatchtest"
)

// TestSetupWithManager_TheRegistrySwitchEnqueuesEveryOrganization starts the
// controller SetupWithManager builds and changes the variables document, and
// nothing else: every Organization is reconciled again. Without the watch on
// the document nothing is.
func TestSetupWithManager_TheRegistrySwitchEnqueuesEveryOrganization(t *testing.T) {
	srv := upstreamwatchtest.Serve(t,
		map[string]string{"SOVEREIGN_CONSUME": "origin", "LOCAL_REGISTRY_HOST": localRegistry},
		map[string]string{"SOVEREIGN_CONSUME": "local", "LOCAL_REGISTRY_HOST": localRegistry})
	scheme := watchScheme(t)
	rec := &recorder{seen: make(chan string, 64), started: make(chan struct{})}
	informers := &informertest.FakeInformers{Scheme: scheme, InformersByGVK: map[schema.GroupVersionKind]toolscache.SharedIndexInformer{
		orgapi.GroupVersion.WithKind("Organization"): &controllertest.FakeInformer{},
		helmReleaseGVK:     &controllertest.FakeInformer{},
		gatewayGVK:         &controllertest.FakeInformer{},
		certificateGVK:     &controllertest.FakeInformer{},
		sourcehandover.GVK: &controllertest.FakeInformer{},
		userAccessGVK:      &controllertest.FakeInformer{},
		rbacv1.SchemeGroupVersion.WithKind("RoleBinding"): &controllertest.FakeInformer{},
	}}
	skip := true
	mgr, err := manager.New(&rest.Config{Host: srv.URL()}, manager.Options{
		Scheme:     scheme,
		Logger:     funcr.New(rec.managerLog, funcr.Options{}),
		Metrics:    metricsserver.Options{BindAddress: "0"},
		Controller: config.Controller{SkipNameValidation: &skip},
		NewCache:   func(*rest.Config, cache.Options) (cache.Cache, error) { return informers, nil },
	})
	if err != nil {
		t.Fatalf("manager: %v", err)
	}
	// The Organizations are listed and not found by name, so a reconcile ends
	// at its first read and never asks for another by itself.
	cl := interceptor.NewClient(
		fake.NewClientBuilder().WithScheme(scheme).WithObjects(orgNamed("one", "one", ""), orgNamed("two", "two", "")).Build(),
		interceptor.Funcs{Get: func(_ context.Context, _ client.WithWatch, key client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
			return apierrors.NewNotFound(schema.GroupResource{Resource: "organizations"}, key.Name)
		}})
	r := &Reconciler{Client: cl, Log: funcr.New(rec.reconcilerLog, funcr.Options{}), Offer: staticOffer{doc: offer.Default()}, VClusterImageRegistry: originRegistry}
	if err := r.SetupWithManager(mgr); err != nil {
		t.Fatalf("SetupWithManager: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("manager: %v", err)
		}
	})

	both := func(when, host string) {
		t.Helper()
		want := map[string]bool{"one": true, "two": true}
		deadline := time.After(20 * time.Second)
		for len(want) > 0 {
			select {
			case name := <-rec.seen:
				if !want[name] {
					t.Fatalf("%s: a second reconcile of %q while waiting for %v", when, name, want)
				}
				delete(want, name)
			case <-deadline:
				t.Fatalf("%s: not reconciled within 20s: %v", when, want)
			}
		}
		if got, err := r.vclusterImageRegistry(); err != nil || got != host {
			t.Fatalf("%s: the registry is %q, %v; want %s", when, got, err, host)
		}
	}
	both("the document is read", originRegistry)
	srv.Switch()
	both("the document says local", localRegistry)
}
