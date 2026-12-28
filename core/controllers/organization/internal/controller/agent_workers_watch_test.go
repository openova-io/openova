package controller

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	toolscache "k8s.io/client-go/tools/cache"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache/informertest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllertest"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/openova-io/openova/core/controllers/organization/internal/gitops"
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

func agentPool(namespace, name string, want, have int64) *unstructured.Unstructured {
	p := watchObject(workerPoolGVK)
	p.SetNamespace(namespace)
	p.SetName(name)
	p.Object["spec"] = map[string]any{"replicas": want}
	p.Object["status"] = map[string]any{"readyReplicas": have}
	return p
}

// TestAgentWorkersWatch: the controller starts on a Sovereign without the agent
// platform and watches no WorkerPool there. Once a reconcile has read the kit's
// release, a change of the workers of an Organization enqueues that
// Organization, and nothing else about a WorkerPool enqueues any.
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
		workerPoolGVK:      pools,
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

	if in, err := r.agentRuntimeInputs(ctx); in != nil || err != nil {
		t.Fatalf("without the platform: inputs %+v, %v", in, err)
	}
	select {
	case <-pools.begun:
		t.Fatal("WorkerPools are watched on a Sovereign without the agent platform")
	case <-time.After(300 * time.Millisecond):
	}

	kit, _ := kitKagentRelease(t)
	if err := r.Create(ctx, kit); err != nil {
		t.Fatal(err)
	}
	for range 2 { // every reconcile reads the release; the watch begins once
		if in, err := r.agentRuntimeInputs(ctx); in == nil || err != nil {
			t.Fatalf("with the platform: inputs %+v, %v", in, err)
		}
	}
	select {
	case <-pools.begun:
	case <-time.After(20 * time.Second):
		t.Fatal("the platform is there and no WorkerPool is watched after 20s")
	}

	const name = "kagent-default"
	spaceA, spaceB := gitops.AgentWorkerNamespace("workers-a-held"), gitops.AgentWorkerNamespace("workers-b-held")

	// Dropped events come first: with one worker, a reconcile of "workers-b"
	// would come before the one awaited next.
	pools.Add(agentPool("workers-b-held", name, 0, 0))
	pools.Add(agentPool(spaceB, "another-pool", 1, 0))
	relabelled := agentPool(spaceB, name, 1, 0)
	relabelled.SetLabels(map[string]string{"touched": "yes"})
	pools.Update(agentPool(spaceB, name, 1, 0), relabelled)

	pools.Add(agentPool(spaceA, name, 1, 0))
	rec.waitFor(t, "workers-a")
	pools.Update(agentPool(spaceA, name, 1, 0), agentPool(spaceA, name, 1, 1)) // ready
	rec.waitFor(t, "workers-a")
	pools.Update(agentPool(spaceA, name, 1, 1), agentPool(spaceA, name, 1, 0)) // lost later
	rec.waitFor(t, "workers-a")
	pools.Update(agentPool(spaceA, name, 1, 1), agentPool(spaceA, name, 2, 1)) // more asked for
	rec.waitFor(t, "workers-a")
	pools.Delete(agentPool(spaceA, name, 2, 1))
	rec.waitFor(t, "workers-a")

	for _, got := range rec.reconciled() {
		if got != "workers-a" {
			t.Fatalf("an event that must be dropped enqueued %s; reconciled: %v", got, rec.reconciled())
		}
	}
}

// TestAgentWorkersUnreadableKeepsTheSafetyNet: an Organization that is otherwise
// fully provisioned sets no timer while its workers are awaited, for the watch
// announces them; a WorkerPool that could not be read is read again by the net.
func TestAgentWorkersUnreadableKeepsTheSafetyNet(t *testing.T) {
	t.Parallel()
	for reason, want := range map[string]time.Duration{agentWorkersPending: 0, agentWorkersUnreadable: 10 * time.Minute} {
		t.Run(reason, func(t *testing.T) {
			kit, pin := kitKagentRelease(t)
			hr := watchObject(helmReleaseGVK)
			hr.SetNamespace("acme")
			hr.SetName(gitops.AgentRuntimeRelease)
			hr.Object["spec"] = map[string]any{"chart": map[string]any{"spec": map[string]any{"version": pin}}}
			hr.Object["status"] = map[string]any{"observedGeneration": int64(0), "conditions": []any{
				map[string]any{"type": "Ready", "status": "True", "message": "installed"}}}
			r, _, _ := makeReconciler(t, sampleOrg(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "acme"}},
				readyVClusterHR("acme"), boundaryLimitRange("acme"), boundaryResourceQuota("acme"), platformResourceQuota("acme"), kit, hr)
			if reason == agentWorkersUnreadable {
				r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if obj.GetObjectKind().GroupVersionKind() == workerPoolGVK {
							return errors.New("the API server is away")
						}
						return c.Get(ctx, key, obj, opts...)
					},
				})
			}
			res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "acme"}})
			if err != nil {
				t.Fatalf("reconcile: %v", err)
			}
			if c := storedConditionOf(t, r, "acme", agentRuntimeConditionType); c.Status != "False" || c.Reason != reason {
				t.Fatalf("condition %+v, want False %s", c, reason)
			}
			if res.Requeue || res.RequeueAfter != want {
				t.Fatalf("the next look comes after %s, want %s", res.RequeueAfter, want)
			}
		})
	}
}
