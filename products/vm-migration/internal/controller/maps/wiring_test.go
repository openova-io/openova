package maps

import (
	"context"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	batchv1 "k8s.io/api/batch/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache/informertest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllertest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	migrationv1alpha1 "github.com/openova-io/openova/products/vm-migration/api/v1alpha1"
)

// fakeCache is the fake cache of controller-runtime behind a lock, so the test
// reads the informers a controller asked for without a data race. Unlike the
// fake cache it keeps the field indexes added to it.
type fakeCache struct {
	*informertest.FakeInformers
	mu      sync.Mutex
	indexes map[string]client.IndexerFunc
}

func newFakeCache(s *runtime.Scheme) *fakeCache {
	return &fakeCache{FakeInformers: &informertest.FakeInformers{Scheme: s}, indexes: map[string]client.IndexerFunc{}}
}

func (c *fakeCache) IndexField(ctx context.Context, obj client.Object, field string, extract client.IndexerFunc) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	gvk, err := apiutil.GVKForObject(obj, c.Scheme)
	if err != nil {
		return err
	}
	c.indexes[gvk.Kind+" "+field] = extract
	return c.FakeInformers.IndexField(ctx, obj, field, extract)
}

func (c *fakeCache) GetInformer(ctx context.Context, obj client.Object, opts ...cache.InformerGetOption) (cache.Informer, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.FakeInformers.GetInformer(ctx, obj, opts...)
}

func (c *fakeCache) GetInformerForKind(ctx context.Context, gvk schema.GroupVersionKind, opts ...cache.InformerGetOption) (cache.Informer, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.FakeInformers.GetInformerForKind(ctx, gvk, opts...)
}

// kinds are the kinds the started controller watches, "group/Kind" each.
func (c *fakeCache) kinds() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var kinds []string
	for gvk := range c.InformersByGVK {
		kinds = append(kinds, gvk.Group+"/"+gvk.Kind)
	}
	sort.Strings(kinds)
	return kinds
}

// informer is the fake informer of the kind of obj: an object added to it or
// updated on it reaches the event handlers the controller gave that kind.
func (c *fakeCache) informer(t *testing.T, obj client.Object) *controllertest.FakeInformer {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	i, err := c.FakeInformerFor(context.Background(), obj)
	if err != nil {
		t.Fatal(err)
	}
	return i
}

// startedSink is a log sink that closes started when a controller logs that it
// starts its workers, which controller-runtime does only after every watch of
// the controller asked the cache for its informer.
type startedSink struct {
	once    *sync.Once
	started chan struct{}
}

func (s startedSink) Init(logr.RuntimeInfo)          {}
func (s startedSink) Enabled(int) bool               { return true }
func (s startedSink) Error(error, string, ...any)    {}
func (s startedSink) WithValues(...any) logr.LogSink { return s }
func (s startedSink) WithName(string) logr.LogSink   { return s }
func (s startedSink) Info(_ int, msg string, _ ...any) {
	if msg == "Starting workers" {
		s.once.Do(func() { close(s.started) })
	}
}

// restMapper maps the kinds of the test without an API server, as an owner
// reference is mapped: the maps, providers and Jobs are namespaced, the
// StorageClasses are not.
func restMapper(*rest.Config, *http.Client) (meta.RESTMapper, error) {
	m := meta.NewDefaultRESTMapper(nil)
	for _, gvk := range []schema.GroupVersionKind{
		migrationv1alpha1.GroupVersion.WithKind("NetworkMap"),
		migrationv1alpha1.GroupVersion.WithKind("StorageMap"),
		migrationv1alpha1.GroupVersion.WithKind("SourceProvider"),
		batchv1.SchemeGroupVersion.WithKind("Job"),
	} {
		m.Add(gvk, meta.RESTScopeNamespace)
	}
	m.Add(storagev1.SchemeGroupVersion.WithKind("StorageClass"), meta.RESTScopeRoot)
	return m, nil
}

// newManager is a manager that is never reachable: its address is unroutable,
// it binds no port and it contacts no cluster; its cache is fc.
func newManager(t *testing.T, s *runtime.Scheme, fc *fakeCache, log logr.Logger) ctrl.Manager {
	t.Helper()
	skip := true
	mgr, err := ctrl.NewManager(&rest.Config{Host: "http://127.0.0.1:1"}, ctrl.Options{
		Scheme:                 s,
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
		Controller:             ctrlconfig.Controller{SkipNameValidation: &skip},
		Logger:                 log,
		NewCache:               func(*rest.Config, cache.Options) (cache.Cache, error) { return fc, nil },
		MapperProvider:         restMapper,
	})
	if err != nil {
		t.Fatal(err)
	}
	return mgr
}

// ownedJob is a Job the map kind/name controls, as the describe-refs Jobs are.
func ownedJob(kind, name string) *batchv1.Job {
	controller := true
	return &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Namespace: testNS, Name: "describe-refs-" + name, OwnerReferences: []metav1.OwnerReference{{
		APIVersion: migrationv1alpha1.GroupVersion.String(), Kind: kind, Name: name, Controller: &controller,
	}}}}
}

// changed is o with a new label at generation gen.
func changed[T client.Object](o T, gen int64) T {
	c := o.DeepCopyObject().(T)
	c.SetLabels(map[string]string{"changed": fmt.Sprint(gen)})
	c.SetGeneration(gen)
	return c
}

// reconciledUntil are the maps reconciled before the map last, sorted.
func reconciledUntil(t *testing.T, reconciled <-chan string, last string) []string {
	t.Helper()
	var got []string
	timeout := time.After(10 * time.Second)
	for {
		select {
		case key := <-reconciled:
			if key == last {
				sort.Strings(got)
				return got
			}
			got = append(got, key)
		case <-timeout:
			t.Fatalf("%s was not reconciled within 10s; reconciled before it: %q", last, got)
			return nil
		}
	}
}

// TestEachControllerWatchesWhatItsMapsName sets up one map controller alone on
// a manager with a fake cache and no cluster. It must index its maps by what
// they name and watch its map kind, the Jobs it owns and every kind a map
// names, so a change of a provider or a StorageClass checks the maps again.
// Events pushed through the fake informers must reach Reconcile as the maps
// they concern, and a map changed at its generation must not.
func TestEachControllerWatchesWhatItsMapsName(t *testing.T) {
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := migrationv1alpha1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	cfg := Config{Namespace: testNS, WorkerImage: testWorker, WorkerPool: "migration"}

	nm := networkMap()
	nmOther := networkMap()
	nmOther.Name, nmOther.UID, nmOther.Spec.Provider = "nm-other", "nm-other-uid", "vc-2"
	sm := storageMap()
	smFast := storageMap()
	smFast.Name, smFast.UID, smFast.Spec.Map = "sm-fast", "sm-fast-uid", smFast.Spec.Map[:2]

	// event adds obj, or updates old to obj; want are the maps then reconciled.
	type event struct {
		name     string
		old, obj client.Object
		want     []string
	}
	for _, c := range []struct {
		name    string
		setup   func(c client.Client, pods client.Reader) func(ctrl.Manager) error
		objects []client.Object
		sample  client.Object
		indexes map[string][]string
		kinds   []string
		flush   func(name string) client.Object
		events  []event
	}{
		{
			name: "network maps",
			setup: func(c client.Client, pods client.Reader) func(ctrl.Manager) error {
				return (&NetworkMapReconciler{Client: c, Pods: pods, Config: cfg}).SetupWithManager
			},
			objects: []client.Object{nm, nmOther},
			sample:  networkMap(),
			indexes: map[string][]string{"NetworkMap " + ProviderField: {"vc"}},
			kinds:   []string{"batch/Job", "migration.openova.io/NetworkMap", "migration.openova.io/SourceProvider"},
			flush: func(name string) client.Object {
				return &migrationv1alpha1.NetworkMap{ObjectMeta: metav1.ObjectMeta{Namespace: testNS, Name: name, Generation: 1}}
			},
			events: []event{
				{name: "the provider the map names", obj: readyProvider(), want: []string{testNS + "/nm"}},
				{name: "a Job the map controls", obj: ownedJob("NetworkMap", "nm"), want: []string{testNS + "/nm"}},
				{name: "the map changed at its generation", old: nm, obj: changed(nm, 1)},
				{name: "the map at a new generation", old: nm, obj: changed(nm, 2), want: []string{testNS + "/nm"}},
			},
		},
		{
			name: "storage maps",
			setup: func(c client.Client, pods client.Reader) func(ctrl.Manager) error {
				return (&StorageMapReconciler{Client: c, Pods: pods, Config: cfg}).SetupWithManager
			},
			objects: []client.Object{sm, smFast},
			sample:  storageMap(),
			indexes: map[string][]string{
				"StorageMap " + ProviderField:     {"vc"},
				"StorageMap " + StorageClassField: {"fast", "slow"},
			},
			kinds: []string{"batch/Job", "migration.openova.io/SourceProvider", "migration.openova.io/StorageMap", "storage.k8s.io/StorageClass"},
			flush: func(name string) client.Object {
				return &migrationv1alpha1.StorageMap{ObjectMeta: metav1.ObjectMeta{Namespace: testNS, Name: name, Generation: 1}}
			},
			events: []event{
				{name: "the provider both maps name", obj: readyProvider(), want: []string{testNS + "/sm", testNS + "/sm-fast"}},
				{name: "a class one map names", obj: storageClass("slow"), want: []string{testNS + "/sm"}},
				{name: "a class both maps name", obj: storageClass("fast"), want: []string{testNS + "/sm", testNS + "/sm-fast"}},
				{name: "a Job the map controls", obj: ownedJob("StorageMap", "sm"), want: []string{testNS + "/sm"}},
				{name: "the map changed at its generation", old: sm, obj: changed(sm, 1)},
				{name: "the map at a new generation", old: sm, obj: changed(sm, 2), want: []string{testNS + "/sm"}},
			},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			// The reconciler's client hands each map it is asked for to the
			// test and answers that the map is gone, so the reconcile ends.
			reconciled := make(chan string, 64)
			objects := make([]client.Object, 0, len(c.objects))
			for _, o := range c.objects {
				objects = append(objects, o.DeepCopyObject().(client.Object))
			}
			cl := fake.NewClientBuilder().WithScheme(s).WithObjects(objects...).
				WithIndex(&migrationv1alpha1.NetworkMap{}, ProviderField, mapProvider).
				WithIndex(&migrationv1alpha1.StorageMap{}, ProviderField, mapProvider).
				WithIndex(&migrationv1alpha1.StorageMap{}, StorageClassField, storageClasses).
				WithInterceptorFuncs(interceptor.Funcs{
					Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						switch obj.(type) {
						case *migrationv1alpha1.NetworkMap, *migrationv1alpha1.StorageMap:
							reconciled <- key.String()
							return apierrors.NewNotFound(schema.GroupResource{}, key.Name)
						}
						return cl.Get(ctx, key, obj, opts...)
					},
				}).Build()

			// A reconciler without a pod reader is refused.
			if err := c.setup(cl, nil)(newManager(t, s, newFakeCache(s), logr.Discard())); err == nil {
				t.Error("a reconciler without a pod reader was set up; want it refused")
			}

			fc := newFakeCache(s)
			sink := startedSink{once: &sync.Once{}, started: make(chan struct{})}
			mgr := newManager(t, s, fc, logr.New(sink))
			if err := c.setup(cl, cl)(mgr); err != nil {
				t.Fatal(err)
			}
			fc.mu.Lock()
			indexes := map[string][]string{}
			for key, extract := range fc.indexes {
				indexes[key] = extract(c.sample)
			}
			fc.mu.Unlock()
			if !reflect.DeepEqual(indexes, c.indexes) {
				t.Errorf("field indexes extract %q; want %q", indexes, c.indexes)
			}

			ctx, cancel := context.WithCancel(context.Background())
			var stopErr error
			stopped := make(chan struct{})
			go func() {
				stopErr = mgr.Start(ctx)
				close(stopped)
			}()
			t.Cleanup(func() {
				cancel()
				<-stopped
				if stopErr != nil {
					t.Errorf("manager stopped with %v", stopErr)
				}
			})
			select {
			case <-sink.started:
			case <-stopped:
				t.Fatalf("manager stopped before the controller started: %v", stopErr)
			}
			if got := fc.kinds(); !reflect.DeepEqual(got, c.kinds) {
				t.Errorf("the started controller watches %q; want %q", got, c.kinds)
			}

			// After each event a new map is added: one worker reconciles in
			// order, so what is reconciled before it is what the event caused.
			for i, ev := range c.events {
				if ev.old == nil {
					fc.informer(t, ev.obj).Add(ev.obj)
				} else {
					fc.informer(t, ev.obj).Update(ev.old, ev.obj)
				}
				flush := c.flush(fmt.Sprintf("flush-%d", i))
				fc.informer(t, flush).Add(flush)
				if got := reconciledUntil(t, reconciled, client.ObjectKeyFromObject(flush).String()); !slices.Equal(got, ev.want) {
					t.Errorf("%s: reconciled %q; want %q", ev.name, got, ev.want)
				}
			}
		})
	}
}
