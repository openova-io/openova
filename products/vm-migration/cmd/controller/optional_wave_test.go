package main

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	fakediscovery "k8s.io/client-go/discovery/fake"
	"k8s.io/client-go/rest"
	clienttesting "k8s.io/client-go/testing"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache/informertest"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	migrationv1alpha1 "github.com/openova-io/openova/products/vm-migration/api/v1alpha1"
)

// allResources are the resources of the migration group a current install
// serves; allResources[:5] is an install whose definitions predate waves.
var allResources = []string{"sourceproviders", "networkmaps", "storagemaps", "migrationplans", "migrations", "migrationwaves"}

// discoveryOf is a fake discovery whose migration group version serves
// resources.
func discoveryOf(resources ...string) *fakediscovery.FakeDiscovery {
	list := &metav1.APIResourceList{GroupVersion: migrationv1alpha1.GroupVersion.String()}
	for _, r := range resources {
		list.APIResources = append(list.APIResources, metav1.APIResource{Name: r})
	}
	return &fakediscovery.FakeDiscovery{Fake: &clienttesting.Fake{Resources: []*metav1.APIResourceList{list}}}
}

func TestWavesServedAsksDiscovery(t *testing.T) {
	failing := &fakediscovery.FakeDiscovery{Fake: &clienttesting.Fake{}}
	failing.AddReactor("get", "resource", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("connection refused")
	})
	cases := []struct {
		name    string
		disc    *fakediscovery.FakeDiscovery
		want    bool
		wantErr bool
	}{
		{"the kind is served", discoveryOf(allResources...), true, false},
		{"the group is served without the kind", discoveryOf(allResources[:5]...), false, false},
		{"the group is not served", &fakediscovery.FakeDiscovery{Fake: &clienttesting.Fake{}}, false, false},
		{"discovery fails", failing, false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := wavesServed(tc.disc)
			if got != tc.want || (err != nil) != tc.wantErr {
				t.Fatalf("wavesServed = %v, %v; want %v, error %v", got, err, tc.want, tc.wantErr)
			}
		})
	}
}

func TestManagerOptionsCacheOnlyTheWaveDefinition(t *testing.T) {
	scheme, err := newScheme()
	if err != nil {
		t.Fatal(err)
	}
	o := managerOptions(scheme, "vm-migration-system")
	if len(o.Cache.ByObject) != 1 {
		t.Fatalf("cache by object = %v, want only the definitions", o.Cache.ByObject)
	}
	for obj, by := range o.Cache.ByObject {
		if _, ok := obj.(*apiextensionsv1.CustomResourceDefinition); !ok {
			t.Errorf("the cache selects %T, want CustomResourceDefinition", obj)
		}
		if by.Field == nil || by.Field.String() != "metadata.name="+waveDefinition {
			t.Errorf("the definitions are selected by %v, want metadata.name=%s", by.Field, waveDefinition)
		}
	}
}

// waveCRD is the definition of MigrationWave, established when established.
func waveCRD(name string, established, served bool) *apiextensionsv1.CustomResourceDefinition {
	crd := &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group:    migrationv1alpha1.GroupVersion.Group,
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{Name: migrationv1alpha1.GroupVersion.Version, Served: served, Storage: true}},
		},
	}
	if established {
		crd.Status.Conditions = []apiextensionsv1.CustomResourceDefinitionCondition{{Type: apiextensionsv1.Established, Status: apiextensionsv1.ConditionTrue}}
	}
	return crd
}

func TestWaveDefinitionTakesTheWavesUpOnlyOnceEstablishedAndServed(t *testing.T) {
	scheme, err := newScheme()
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		objs []*apiextensionsv1.CustomResourceDefinition
		req  string
		want int
	}{
		{"no definition yet", nil, waveDefinition, 0},
		{"not established", []*apiextensionsv1.CustomResourceDefinition{waveCRD(waveDefinition, false, true)}, waveDefinition, 0},
		{"the version is not served", []*apiextensionsv1.CustomResourceDefinition{waveCRD(waveDefinition, true, false)}, waveDefinition, 0},
		{"another definition", []*apiextensionsv1.CustomResourceDefinition{waveCRD("migrations.migration.openova.io", true, true)}, "migrations.migration.openova.io", 0},
		{"established and served", []*apiextensionsv1.CustomResourceDefinition{waveCRD(waveDefinition, true, true)}, waveDefinition, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := fake.NewClientBuilder().WithScheme(scheme)
			for _, o := range tc.objs {
				b = b.WithObjects(o)
			}
			calls := 0
			r := &waveDefinitionReconciler{client: b.Build(), takeUp: func() error { calls++; return nil }}
			if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: tc.req}}); err != nil {
				t.Fatal(err)
			}
			if calls != tc.want {
				t.Fatalf("the waves were taken up %d times, want %d", calls, tc.want)
			}
		})
	}
}

// lines collects log lines behind a lock: the controllers log from their own
// goroutines.
type lines struct {
	mu  sync.Mutex
	all []string
}

func (l *lines) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.all = append(l.all, string(p))
	return len(p), nil
}

func (l *lines) add(s string) { _, _ = l.Write([]byte(s)) }

// count is the number of lines that hold every part.
func (l *lines) count(parts ...string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, line := range l.all {
		all := true
		for _, p := range parts {
			all = all && strings.Contains(line, p)
		}
		if all {
			n++
		}
	}
	return n
}

// has reports whether one line holds every part.
func (l *lines) has(parts ...string) bool { return l.count(parts...) > 0 }

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestControllerStartsWithoutWavesAndTakesThemUpWhenTheDefinitionAppears
// starts the manager on a fake cache with a discovery that does not serve
// MigrationWave, as after an upgrade that did not apply the new definition. No
// controller watches waves, so the cache sync cannot fail on them, and the log
// says why; once the definition arrives established, the Migration controller
// watches waves and the wave controller runs, with no restart.
func TestControllerStartsWithoutWavesAndTakesThemUpWhenTheDefinitionAppears(t *testing.T) {
	scheme, err := newScheme()
	if err != nil {
		t.Fatal(err)
	}
	informers := &lockedInformers{FakeInformers: &informertest.FakeInformers{Scheme: scheme}}
	ctrlLog := &lines{}
	skip := true
	mgr, err := ctrl.NewManager(&rest.Config{Host: "http://127.0.0.1:1"}, ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
		Controller:             ctrlconfig.Controller{SkipNameValidation: &skip},
		// Verbosity 5 logs "Reconcile successful" after each reconcile.
		Logger: funcr.New(func(_, args string) { ctrlLog.add(args) }, funcr.Options{Verbosity: 5}),
		NewCache: func(*rest.Config, cache.Options) (cache.Cache, error) {
			return informers, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	crd := waveCRD(waveDefinition, true, true)
	rec := &recordingManager{Manager: mgr, client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(crd).Build()}
	env := fullEnv()
	env["LANDING_JSON"] = imageLanding
	cfg, err := loadConfig(getenv(env))
	if err != nil {
		t.Fatal(err)
	}
	logged := &lines{}
	if err := registerReconcilers(rec, cfg, discoveryOf(allResources[:5]...), slog.New(slog.NewTextHandler(logged, nil))); err != nil {
		t.Fatal(err)
	}
	if !logged.has("the API server does not serve MigrationWave", "definition="+waveDefinition) {
		t.Fatalf("the log %q does not say the controller starts without waves", logged.all)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	wave := migrationv1alpha1.GroupVersion.WithKind("MigrationWave")
	definition := apiextensionsv1.SchemeGroupVersion.WithKind("CustomResourceDefinition")
	// Every watch of a controller is in place once it starts its workers.
	for _, name := range []string{"migration", "migrationwave-definition"} {
		waitFor(t, "the workers of "+name, func() bool {
			return ctrlLog.has(`"msg"="Starting workers"`, `"controller"="`+name+`"`)
		})
	}
	if n := informers.handlersOf(wave); n != 0 {
		t.Fatalf("%d watches of MigrationWave before its definition is served, want none", n)
	}
	if n := informers.handlersOf(definition); n != 1 {
		t.Fatalf("%d watches of the definitions, want 1", n)
	}
	if n := informers.handlersOf(corev1.SchemeGroupVersion.WithKind("Pod")); n != 1 {
		t.Fatalf("%d watches of pods, want the one of the Migration controller", n)
	}

	// The definition arrives established. The fake informer sends the event to
	// the handlers it holds; it is sent again until the waves are taken up.
	send := func() {
		informers.mu.Lock()
		defer informers.mu.Unlock()
		if fi, err := informers.FakeInformerFor(ctx, &apiextensionsv1.CustomResourceDefinition{}); err == nil {
			fi.Add(crd)
		}
	}
	takenUp := "the API server serves MigrationWave now"
	waitFor(t, "the waves taken up", func() bool {
		send()
		return informers.handlersOf(wave) == 2 && logged.has(takenUp)
	})
	waitFor(t, "the workers of migrationwave", func() bool {
		return ctrlLog.has(`"msg"="Starting workers"`, `"controller"="migrationwave"`)
	})
	// Later events of the definition (its status, a resync) take nothing up
	// again: no second wave watch on the Migration controller. Of two more
	// reconciles at most one is the one that took the waves up.
	reconciled := func() int {
		return ctrlLog.count(`"msg"="Reconcile successful"`, `"controller"="migrationwave-definition"`)
	}
	before := reconciled()
	for i := 1; i <= 2; i++ {
		send()
		waitFor(t, "a later reconcile of the definition", func() bool { return reconciled() >= before+i })
	}
	if n := logged.count(takenUp); n != 1 {
		t.Fatalf("the waves were taken up %d times, want once", n)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("manager stopped with %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("manager did not stop")
	}
	if n := informers.handlersOf(wave); n != 2 {
		t.Errorf("%d watches of MigrationWave, want the Migration controller's and the wave controller's", n)
	}
	var controllers int
	for _, r := range rec.added {
		if _, ok := r.(controller.Controller); ok {
			controllers++
		}
	}
	if controllers != 7 {
		t.Errorf("%d controllers added, want the six at start and the wave controller", controllers)
	}
}
