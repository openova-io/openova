package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	toolscache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache/informertest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllertest"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	orgapi "github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
	"github.com/openova-io/openova/core/controllers/organization/internal/sourcehandover"
	"github.com/openova-io/openova/core/controllers/pkg/offer"
	"github.com/openova-io/openova/core/controllers/pkg/regions"
)

// databasesUnserved is an informer set of an API server that does not serve
// the kind of the database operator while unserved is set.
type databasesUnserved struct {
	*informertest.FakeInformers
	unserved bool
	asked    chan struct{}
}

func (c *databasesUnserved) GetInformer(ctx context.Context, obj client.Object, opts ...cache.InformerGetOption) (cache.Informer, error) {
	if c.unserved && obj.GetObjectKind().GroupVersionKind() == cnpgClusterGVK {
		select {
		case c.asked <- struct{}{}:
		default:
		}
		return nil, &meta.NoKindMatchError{GroupKind: cnpgClusterGVK.GroupKind(), SearchedVersions: []string{cnpgClusterGVK.Version}}
	}
	return c.FakeInformers.GetInformer(ctx, obj, opts...)
}

// startWithDatabases runs the controller of r over fake informers until the
// test ends and returns once its workers run.
func startWithDatabases(t *testing.T, r *Reconciler, databases toolscache.SharedIndexInformer, unserved bool) (*recorder, *databasesUnserved) {
	t.Helper()
	scheme := watchScheme(t)
	rec := &recorder{seen: make(chan string, 64), started: make(chan struct{})}
	informers := &databasesUnserved{unserved: unserved, asked: make(chan struct{}, 1), FakeInformers: &informertest.FakeInformers{
		Scheme: scheme, InformersByGVK: map[schema.GroupVersionKind]toolscache.SharedIndexInformer{
			orgapi.GroupVersion.WithKind("Organization"): &controllertest.FakeInformer{},
			helmReleaseGVK:     &controllertest.FakeInformer{},
			gatewayGVK:         &controllertest.FakeInformer{},
			certificateGVK:     &controllertest.FakeInformer{},
			sourcehandover.GVK: &controllertest.FakeInformer{},
			userAccessGVK:      &controllertest.FakeInformer{},
			rbacv1.SchemeGroupVersion.WithKind("RoleBinding"): &controllertest.FakeInformer{},
			cnpgClusterGVK: databases,
		}}}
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
	return rec, informers
}

func watchedDatabases() *watchedInformer {
	return &watchedInformer{FakeInformer: &controllertest.FakeInformer{}, begun: make(chan struct{})}
}

func (w *watchedInformer) awaitBegun(t *testing.T) {
	t.Helper()
	select {
	case <-w.begun:
	case <-time.After(20 * time.Second):
		t.Fatal("the databases are not watched after 20s")
	}
}

// The order of a second website on a pair: the quota holds the first one's
// copies, the second one's database appears, and that event alone, with no
// other look at the Organization, makes the quota hold its copies too.
func TestSecondWebsitesDatabaseRaisesPlanStorage(t *testing.T) {
	org := sampleOrg()
	org.Spec.PlanSlug = "s"
	r, gs, _ := makeReconciler(t, org, websiteDatabase("acme", "a", "10Gi", 3, true))
	r.Regions, r.RegionGit = testRegions, newFakeRegionGit()
	databases := watchedDatabases()
	startWithDatabases(t, r, databases, false)
	databases.awaitBegun(t)

	quotaSays := func(want string) bool {
		f, _ := committedFile(gs, "acme/catalyst-tenant/vcluster/planstorage.yaml")
		return strings.Contains(string(f.content), `requests.storage: "`+want+`"`)
	}
	await := func(want string) {
		t.Helper()
		for end := time.Now().Add(20 * time.Second); !quotaSays(want); time.Sleep(20 * time.Millisecond) {
			if time.Now().After(end) {
				f, _ := committedFile(gs, "acme/catalyst-tenant/vcluster/planstorage.yaml")
				t.Fatalf("the quota in Git does not say %s after 20s:\n%s", want, f.content)
			}
		}
	}
	databases.Add(websiteDatabase("acme", "a", "10Gi", 3, true))
	await("104Gi")

	second := websiteDatabase("acme", "b", "20Gi", 3, true)
	if err := r.Create(context.Background(), second.DeepCopy()); err != nil {
		t.Fatal(err)
	}
	databases.Add(second)
	await("144Gi")
}

// What passes is a change of what the pass counts, and nothing else.
func TestDatabasesWatch(t *testing.T) {
	// Each slug differs from its name, so a reconcile stops at the slug check,
	// which never requeues: every reconcile below is one an event enqueued.
	r, _, _ := makeReconciler(t, orgNamed("shop-a", "shop-a-held", ""), orgNamed("shop-b", "shop-b-held", ""))
	r.Regions, r.RegionGit = testRegions, newFakeRegionGit()
	databases := watchedDatabases()
	rec, _ := startWithDatabases(t, r, databases, false)
	databases.awaitBegun(t)

	const a, b = "shop-a-held", "shop-b-held"
	db := websiteDatabase
	// Dropped events come first: with one worker, a reconcile of "shop-b"
	// would come before the one awaited next.
	databases.Add(db(b, "x", "20Gi", 3, false))
	databases.Add(db(b, "x", "20Gi", 1, true))
	synced := db(b, "x", "20Gi", 3, true)
	synced.SetLabels(map[string]string{"vcluster.loft.sh/managed-by": "vcluster"})
	databases.Add(synced)
	databases.Delete(db(b, "x", "20Gi", 3, false))
	touched := db(b, "x", "20Gi", 3, true)
	touched.Object["status"] = map[string]any{"readyInstances": int64(1)}
	databases.Update(db(b, "x", "20Gi", 3, true), touched)
	databases.Add(db("platform-db", "x", "20Gi", 3, true))

	databases.Add(db(a, "x", "20Gi", 3, true))
	rec.waitFor(t, "shop-a")
	databases.Update(db(a, "x", "20Gi", 3, true), db(a, "x", "40Gi", 3, true)) // larger
	rec.waitFor(t, "shop-a")
	databases.Update(db(a, "x", "40Gi", 3, true), db(a, "x", "40Gi", 2, true)) // fewer copies
	rec.waitFor(t, "shop-a")
	databases.Update(db(a, "x", "40Gi", 2, false), db(a, "x", "40Gi", 2, true)) // marked later
	rec.waitFor(t, "shop-a")
	databases.Delete(db(a, "x", "40Gi", 2, true))
	rec.waitFor(t, "shop-a")

	for _, got := range rec.reconciled() {
		if got != "shop-a" {
			t.Fatalf("an event that must be dropped enqueued %s; reconciled: %v", got, rec.reconciled())
		}
	}
}

// The controller starts where the database operator's kind is not served, and
// in one region it does not watch the databases at all.
func TestDatabasesWatch_StartsWithoutTheKind(t *testing.T) {
	r, _, _ := makeReconciler(t)
	r.Regions, r.RegionGit = testRegions, newFakeRegionGit()
	_, informers := startWithDatabases(t, r, watchedDatabases(), true)
	select {
	case <-informers.asked:
	case <-time.After(20 * time.Second):
		t.Fatal("the kind was not looked for after 20s")
	}

	r, _, _ = makeReconciler(t)
	r.Regions = regions.New(testRegionA)
	databases := watchedDatabases()
	startWithDatabases(t, r, databases, false)
	select {
	case <-databases.begun:
		t.Fatal("the databases are watched in one region")
	case <-time.After(300 * time.Millisecond):
	}
}
