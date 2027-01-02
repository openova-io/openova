package controller

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	toolscache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache/informertest"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllertest"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	orgapi "github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
	"github.com/openova-io/openova/core/controllers/organization/internal/sourcehandover"
	"github.com/openova-io/openova/core/controllers/pkg/offer"
)

// watchedInformer is a fake informer that tells when the watch has begun.
type watchedInformer struct {
	*controllertest.FakeInformer
	once  sync.Once
	begun chan struct{}
}

func (w *watchedInformer) AddEventHandler(h toolscache.ResourceEventHandler) (toolscache.ResourceEventHandlerRegistration, error) {
	reg, err := w.FakeInformer.AddEventHandler(h)
	w.once.Do(func() { close(w.begun) })
	return reg, err
}

// The controller starts on an installation without the agent platform and
// watches no WorkerPool there. Once a reconcile has read the platform's release,
// a change of the workers of an Organization enqueues that Organization, and
// nothing else about a WorkerPool enqueues any.
func TestAgentWorkersWatch(t *testing.T) {
	scheme := watchScheme(t)
	rec := &recorder{seen: make(chan string, 64), started: make(chan struct{})}
	pools := &watchedInformer{FakeInformer: &controllertest.FakeInformer{}, begun: make(chan struct{})}
	informers := &informertest.FakeInformers{Scheme: scheme, InformersByGVK: map[schema.GroupVersionKind]toolscache.SharedIndexInformer{
		orgapi.GroupVersion.WithKind("Organization"): &controllertest.FakeInformer{},
		helmReleaseGVK:     &controllertest.FakeInformer{},
		gatewayGVK:         &controllertest.FakeInformer{},
		certificateGVK:     &controllertest.FakeInformer{},
		sourcehandover.GVK: &controllertest.FakeInformer{},
		userAccessGVK:      &controllertest.FakeInformer{},
		// Every kind the controller watches has its informer here from the
		// start: the fake makes a missing one while the sources start, and it
		// writes its map without a lock.
		rbacv1.SchemeGroupVersion.WithKind("RoleBinding"): &controllertest.FakeInformer{},
		workerPoolGVK: pools,
	}}
	skip := true
	mgr, err := manager.New(&rest.Config{Host: "http://127.0.0.1:1"}, manager.Options{
		Scheme:     scheme,
		Logger:     funcr.New(rec.managerLog, funcr.Options{}),
		Metrics:    metricsserver.Options{BindAddress: "0"},
		Controller: config.Controller{SkipNameValidation: &skip},
		NewCache:   func(*rest.Config, cache.Options) (cache.Cache, error) { return informers, nil },
	})
	if err != nil {
		t.Fatalf("manager: %v", err)
	}
	// Each slug differs from its name, so a reconcile stops at the slug check,
	// which never requeues: every reconcile below is one an event enqueued.
	r, _, _ := makeReconciler(t, orgNamed("workers-a", "workers-a-held", ""), orgNamed("workers-b", "workers-b-held", ""))
	r.Log = funcr.New(rec.reconcilerLog, funcr.Options{})
	r.Offer = staticOffer{doc: offer.Default()}
	if err := r.SetupWithManager(mgr); err != nil {
		t.Fatalf("SetupWithManager: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	select {
	case <-rec.started:
	case err := <-done:
		t.Fatalf("manager stopped before its controller started: %v", err)
	case <-time.After(20 * time.Second):
		t.Fatal("the controller did not start within 20s")
	}

	if rt, err := r.readAgentRuntime(ctx, ""); rt.inputs != nil || err != nil {
		t.Fatalf("without the platform: %+v, %v", rt, err)
	}
	select {
	case <-pools.begun:
		t.Fatal("WorkerPools are watched on an installation without the agent platform")
	case <-time.After(300 * time.Millisecond):
	}

	if err := r.Create(ctx, kitKagentRelease(t)); err != nil {
		t.Fatal(err)
	}
	for range 2 { // every reconcile reads the release; the watch begins once
		if rt, err := r.readAgentRuntime(ctx, ""); rt.inputs == nil || err != nil {
			t.Fatalf("with the platform: %+v, %v", rt, err)
		}
	}
	select {
	case <-pools.begun:
	case <-time.After(20 * time.Second):
		t.Fatal("the platform is there and no WorkerPool is watched after 20s")
	}

	const a, b = "workers-a-held", "workers-b-held"
	// Dropped events come first: with one worker, a reconcile of "workers-b"
	// would come before the one awaited next.
	pools.Add(agentPool(b, "kagent-default", 0, 0))
	pools.Add(agentPool(b, "agents-"+b, 1, 0))
	pools.Add(agentPool("ate-system", "another-pool", 1, 0))
	relabelled := workersOfSlug(b, 1, 0)
	relabelled.SetLabels(map[string]string{"touched": "yes"})
	pools.Update(workersOfSlug(b, 1, 0), relabelled)

	pools.Add(workersOfSlug(a, 1, 0))
	rec.waitFor(t, "workers-a")
	pools.Update(workersOfSlug(a, 1, 0), workersOfSlug(a, 1, 1)) // ready
	rec.waitFor(t, "workers-a")
	pools.Update(workersOfSlug(a, 1, 1), workersOfSlug(a, 1, 0)) // lost later
	rec.waitFor(t, "workers-a")
	pools.Update(workersOfSlug(a, 1, 1), workersOfSlug(a, 2, 1)) // more asked for
	rec.waitFor(t, "workers-a")
	ending := workersOfSlug(a, 2, 1)
	began := metav1.Now()
	ending.SetDeletionTimestamp(&began)
	ending.SetFinalizers([]string{"example.test/held"})
	pools.Update(workersOfSlug(a, 2, 1), ending) // its deletion begins
	rec.waitFor(t, "workers-a")
	pools.Delete(workersOfSlug(a, 2, 1))
	rec.waitFor(t, "workers-a")

	for _, got := range rec.reconciled() {
		if got != "workers-a" {
			t.Fatalf("an event that must be dropped enqueued %s; reconciled: %v", got, rec.reconciled())
		}
	}
}

// An Organization that is otherwise fully provisioned sets no timer while its
// workers are awaited, for the watch announces them.
func TestAgentWorkersAwaitedSetNoTimer(t *testing.T) {
	kit := kitKagentRelease(t)
	r, _, _ := makeReconciler(t, sampleOrg(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "acme"}},
		readyVClusterHR("acme"), boundaryLimitRange("acme"), boundaryResourceQuota("acme"), platformResourceQuota("acme"),
		kit, acmeRelease(chartVersionOf(kit), 3, 3, "True"))
	res, err := r.Reconcile(context.Background(), acmeRequest)
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if c := runtimeCondOf(t, r); c.Status != "False" || c.Reason != agentRuntimeWorkersPending {
		t.Fatalf("condition %+v, want False %s", c, agentRuntimeWorkersPending)
	}
	if res.RequeueAfter != 0 {
		t.Fatalf("the next look comes after %s, want none", res.RequeueAfter)
	}
}
