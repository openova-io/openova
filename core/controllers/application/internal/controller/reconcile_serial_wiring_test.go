package controller

import (
	"context"
	"sort"
	"sync"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/rest"
	toolscache "k8s.io/client-go/tools/cache"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache/informertest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllertest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/openova-io/openova/core/controllers/pkg/regionfile"
)

// wiringCache is the manager's cache in the wiring test: fake informers the
// test drives, list reads answered by an indexed fake client, and a record of
// the indexes SetupWithManager registers and of the handlers its sources added.
type wiringCache struct {
	*informertest.FakeInformers
	reader client.Reader

	mu       sync.Mutex
	indexes  []string
	handlers int
}

// countedInformer adds the handlers of sources that start side by side one by one.
type countedInformer struct {
	*controllertest.FakeInformer
	of *wiringCache
}

func (i countedInformer) AddEventHandler(h toolscache.ResourceEventHandler) (toolscache.ResourceEventHandlerRegistration, error) {
	i.of.mu.Lock()
	defer i.of.mu.Unlock()
	i.of.handlers++
	return i.FakeInformer.AddEventHandler(h)
}

func (c *wiringCache) IndexField(_ context.Context, obj client.Object, field string, _ client.IndexerFunc) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.indexes = append(c.indexes, obj.GetObjectKind().GroupVersionKind().Kind+" "+field)
	return nil
}

func (c *wiringCache) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	return c.reader.List(ctx, list, opts...)
}

func (c *wiringCache) GetInformer(ctx context.Context, obj client.Object, _ ...cache.InformerGetOption) (cache.Informer, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	i, err := c.FakeInformerFor(ctx, obj)
	return countedInformer{i, c}, err
}

func (c *wiringCache) sources() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.handlers
}

// passes is the keys the run loop read, in order (one GET per pass start).
func passes(dyn *dynamicfake.FakeDynamicClient) []string {
	var out []string
	for _, a := range dyn.Actions() {
		if g, ok := a.(interface{ GetName() string }); ok && a.GetVerb() == "get" && a.GetResource().Resource == "applications" {
			out = append(out, a.GetNamespace()+"/"+g.GetName())
		}
	}
	return out
}

// TestSetupWithManager_WiresEveryWatch builds the controller with
// SetupWithManager on a manager, starts it, and sends events through the
// informers: each watch the controller registers reaches the run loop with
// the keys its mapper names, and a change its predicate refuses starts no
// pass. Deleting the For, a Watches or an index registration, or dropping a
// predicate, turns this test red.
func TestSetupWithManager_WiresEveryWatch(t *testing.T) {
	m := watchFixture(t)
	fi := &informertest.FakeInformers{Scheme: newScheme()}
	kinds := []schema.GroupVersionKind{applicationGVK, helmReleaseGVK, environmentGVK, organizationGVK, blueprintGVK}
	informers := map[string]*controllertest.FakeInformer{}
	for _, k := range kinds {
		inf, err := fi.FakeInformerForKind(context.Background(), k)
		if err != nil {
			t.Fatal(err)
		}
		inf.Synced = true
		informers[k.Kind] = inf
	}
	wc := &wiringCache{FakeInformers: fi, reader: m.c}
	skip := true
	mgr, err := ctrl.NewManager(&rest.Config{Host: "http://127.0.0.1:1"}, ctrl.Options{
		NewCache:               func(*rest.Config, cache.Options) (cache.Cache, error) { return wc, nil },
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
		Controller:             config.Controller{SkipNameValidation: &skip},
	})
	if err != nil {
		t.Fatalf("manager: %v", err)
	}
	fg := newFakeGitea()
	r := newReconciler(t, fg) // no Application exists: every pass is one GET
	r.Registry = &variablesDocument{}
	dyn := r.Dynamic.(*dynamicfake.FakeDynamicClient)
	if err := (&Runner{R: r}).SetupWithManager(mgr); err != nil {
		t.Fatalf("SetupWithManager: %v", err)
	}
	wc.mu.Lock()
	got := append([]string(nil), wc.indexes...)
	wc.mu.Unlock()
	var want []string
	for _, ix := range fieldIndexes() {
		want = append(want, ix.kind.Kind+" "+ix.field)
	}
	sort.Strings(got)
	sort.Strings(want)
	if len(got) != len(want) || len(want) != 4 {
		t.Fatalf("indexes registered = %v, want %v", got, want)
	}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("indexes registered = %v, want %v", got, want)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("manager stopped with %v", err)
		}
	}()
	deadline := time.Now().Add(10 * time.Second)
	for wc.sources() < len(kinds)+1 { // the recorder of the Blueprints' settings has one of its own
		if time.Now().After(deadline) {
			t.Fatalf("%d of %d sources started", wc.sources(), len(kinds)+1)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// expect sends one event and waits until the run loop has read every key
	// of want (in any order) and nothing else.
	seen := 0
	expect := func(name string, send func(), want ...string) {
		t.Helper()
		send()
		deadline := time.Now().Add(10 * time.Second)
		for {
			all := passes(dyn)
			if len(all) >= seen+len(want) {
				got := append([]string(nil), all[seen:]...)
				sort.Strings(got)
				w := append([]string(nil), want...)
				sort.Strings(w)
				if len(got) != len(w) {
					t.Fatalf("%s: passes %v, want %v", name, got, w)
				}
				for i := range got {
					if got[i] != w[i] {
						t.Fatalf("%s: passes %v, want %v", name, got, w)
					}
				}
				seen = len(all)
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: passes %v, want %v", name, all[seen:], want)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	// refused sends an event its predicate must refuse, then a marker event:
	// with one worker and a first-in-first-out queue, the marker's pass is
	// the only one.
	refused := func(name string, send func()) {
		t.Helper()
		marker := makeApp("marker", name, "none", "none", "1", "single-region", nil, nil)
		expect(name, func() { send(); informers["Application"].Add(marker) }, "marker/"+name)
	}

	app := makeApp("acme", "obs", "acme-prod", "bp-grafana", "1.0.0", "single-region", []string{testRegionA}, nil)
	expect("Application created", func() { informers["Application"].Add(app) }, "acme/obs")
	appStatus := app.DeepCopy()
	appStatus.Object["status"] = map[string]interface{}{"phase": "Ready"}
	refused("application-status-write", func() { informers["Application"].Update(app, appStatus) })
	appSpec := app.DeepCopy()
	appSpec.SetGeneration(2)
	appSpec.Object["spec"].(map[string]interface{})["parameters"] = map[string]interface{}{"replicas": int64(2)}
	expect("Application spec changed", func() { informers["Application"].Update(app, appSpec) }, "acme/obs")

	owned := map[string]string{regionfile.ApplicationLabel: "obs", regionfile.ApplicationNamespaceLabel: "beta"}
	hrOld := answerHR("Unknown", "Progressing", "installing", 1, 1)
	hrOld.SetLabels(owned)
	hrReady := answerHR("True", "InstallSucceeded", "ok", 1, 1)
	hrReady.SetLabels(owned)
	expect("HelmRelease turns Ready", func() { informers["HelmRelease"].Update(hrOld, hrReady) }, "beta/obs")
	hrNoAnswer := hrReady.DeepCopy()
	_ = unstructured.SetNestedField(hrNoAnswer.Object, "1.0.1", "status", "lastAttemptedRevision")
	refused("helmrelease-status-without-answer", func() { informers["HelmRelease"].Update(hrReady, hrNoAnswer) })
	expect("slot release of a bootstrap-owned Application", func() {
		informers["HelmRelease"].Add(hrObject("flux-system", "bp-postgres-shared", nil))
	}, "catalyst/shared-pg")

	expect("Environment created", func() { informers["Environment"].Add(parentObject("Environment", "beta-prod")) }, "beta/obs", "beta/shop")
	env := makeEnv("acme-dev", "acme", "dev")
	envStatus := env.DeepCopy()
	envStatus.Object["status"] = map[string]interface{}{"phase": "Ready"}
	refused("environment-status", func() { informers["Environment"].Update(env, envStatus) })
	expect("Organization created", func() { informers["Organization"].Add(parentObject("Organization", "beta")) }, "beta/obs", "beta/shop")
	// The realm an Organization reports is status, not spec: its change
	// starts the passes of the Organization's Applications; another status
	// change does not.
	orgOld := parentObject("Organization", "beta")
	orgRealm := orgOld.DeepCopy()
	orgRealm.Object["status"] = map[string]interface{}{"perOrgRealm": map[string]interface{}{"state": "Ready", "realmName": "beta"}}
	expect("Organization realm turns Ready", func() { informers["Organization"].Update(orgOld, orgRealm) }, "beta/obs", "beta/shop")
	orgOther := orgRealm.DeepCopy()
	orgOther.Object["status"].(map[string]interface{})["vcluster"] = map[string]interface{}{"phase": "Ready"}
	refused("organization-status-without-realm", func() { informers["Organization"].Update(orgRealm, orgOther) })
	expect("Blueprint created", func() { informers["Blueprint"].Add(parentObject("Blueprint", "bp-wordpress")) }, "acme/site", "beta/shop")
}
