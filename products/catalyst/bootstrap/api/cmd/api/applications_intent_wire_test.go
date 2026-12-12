package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// emptyCache holds nothing; adoption does not wait for Flux.
type emptyCache struct{}

func (emptyCache) Get(string, string, string, string) *unstructured.Unstructured { return nil }
func (emptyCache) Watch(string, string) (<-chan intent.CacheEvent, func()) {
	return make(chan intent.CacheEvent), func() {}
}

func liveApp(ns, name string, labels map[string]string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "apps.openova.io/v1", "kind": "Application",
		"metadata": map[string]interface{}{"name": name, "namespace": ns},
		"spec": map[string]interface{}{
			"environmentRef": ns + "-prod",
			"blueprintRef":   map[string]interface{}{"name": "bp-wordpress", "version": "1.0.0"},
			"regions":        []interface{}{"rgn-a"},
		},
	}}
	u.SetLabels(labels)
	return u
}

func org(name string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": "orgs.openova.io/v1", "kind": "Organization"}}
	u.SetName(name)
	return u
}

// noRepo is a fake Git in which the repository of globex does not exist
// while noGlobex is true.
type noRepo struct {
	*fake.Writer
	noGlobex *atomic.Bool
}

func (g noRepo) List(ctx context.Context, s gitwrite.Scope, r gitwrite.Repo, dir string) ([]gitwrite.Entry, error) {
	if r.Owner == "globex" && g.noGlobex.Load() {
		return nil, gitwrite.ErrNotFound
	}
	return g.Writer.List(ctx, s, r, dir)
}

// adoptionFixture is an applicationIntent over a fake Git with Organizations
// acme and globex; synced says whether the cache has synced.
func adoptionFixture(t *testing.T, synced bool) (*applicationIntent, *fake.Writer, *atomic.Bool) {
	t.Helper()
	w, noGlobex := fake.New(), &atomic.Bool{}
	t.Cleanup(w.Close)
	d := intent.Deps{Git: noRepo{w, noGlobex}, Cache: emptyCache{}, ClusterID: "c1", FQDN: "t1.omani.works", SyncWait: 10 * time.Second}
	objects := map[string][]*unstructured.Unstructured{
		"organization": {org("globex"), org("acme")},
		"application": {
			liveApp("acme", "site", nil),
			liveApp("acme", "gitea", map[string]string{intent.BootstrapOwnedLabel: "true"}),
			liveApp("globex", "shop", nil),
		},
	}
	return &applicationIntent{
		deps: func() (intent.Deps, error) { return d, nil },
		list: func(clusterID, kind string) ([]*unstructured.Unstructured, error) {
			if clusterID != "c1" {
				return nil, errors.New("unknown cluster " + clusterID)
			}
			return objects[kind], nil
		},
		synced: func(string, string) bool { return synced },
		log:    slog.New(slog.NewTextHandler(io.Discard, nil)),
		run:    make(chan struct{}, 1),
	}, w, noGlobex
}

// The start adoption, as setK8sCache runs it, begins on an unsynced cache
// and adopts every Organization once the cache syncs. A request made while
// the cache syncs waits and is served, the first request after it is served,
// and no request is refused.
func TestApplicationIntentAdoptsEveryOrganizationThenOpensTheRoutes(t *testing.T) {
	a, w, _ := adoptionFixture(t, false)
	synced, looks := &atomic.Bool{}, &atomic.Int32{}
	a.synced = func(string, string) bool { looks.Add(1); return synced.Load() }
	started, served := make(chan struct{}), make(chan error, 1)
	go func() { a.start(context.Background()); close(started) }()
	for looks.Load() == 0 {
		time.Sleep(time.Millisecond) // until the start adoption has seen the unsynced cache
	}
	go func() { _, err := a.get(context.Background(), "acme"); served <- err }()
	time.Sleep(300 * time.Millisecond)
	select {
	case err := <-served:
		t.Fatalf("a request on the unsynced cache answered %v; want it to wait for the sync", err)
	default:
	}
	if n := len(w.Commits()); n != 0 {
		t.Fatalf("%d commits from an unsynced cache; want none", n)
	}
	synced.Store(true)
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("the start adoption did not run once the cache synced")
	}
	if err := <-served; err != nil {
		t.Fatalf("the request made while the cache synced: %v; want it served", err)
	}
	var got [][]string
	for _, c := range w.Commits() {
		got = append(got, append([]string{c.Repo.Owner}, c.Paths...))
	}
	want := [][]string{{"acme", "intent/applications/site.yaml"}, {"globex", "intent/applications/shop.yaml"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("adoption commits %v; want %v (the chart-seeded gitea left out)", got, want)
	}
	if d, err := a.get(context.Background(), "globex"); err != nil || d.ClusterID != "c1" {
		t.Fatalf("the first request of globex after the sync: %v; want the dependencies", err)
	}
	a.adopt(context.Background())
	if n := len(w.Commits()); n != 2 {
		t.Fatalf("after a second adoption %d commits; want still 2", n)
	}
}

// A request answers 503 intent-not-ready only when the cache has not synced
// within its deadline (SyncWait when it has none). Once the cache has synced,
// the first request of an Organization adopts it itself and is served.
func TestApplicationIntentAnswersNotReadyUntilTheCacheHasSynced(t *testing.T) {
	a, w, _ := adoptionFixture(t, false)
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	_, err := a.get(ctx, "acme")
	if status, body := intent.Refusal(err); !errors.Is(err, intent.ErrNotReady) || status != 503 || body["error"] != "intent-not-ready" {
		t.Fatalf("get past the request's deadline: %v (%d %v); want 503 intent-not-ready", err, status, body)
	}
	d, _ := a.deps()
	d.SyncWait = 150 * time.Millisecond
	a.deps = func() (intent.Deps, error) { return d, nil }
	start := time.Now()
	if _, err := a.get(context.Background(), "acme"); !errors.Is(err, intent.ErrNotReady) || time.Since(start) < 150*time.Millisecond {
		t.Fatalf("get without a deadline: %v after %v; want intent.ErrNotReady after SyncWait", err, time.Since(start))
	}
	if n := len(w.Commits()); n != 0 {
		t.Fatalf("%d commits from an unsynced cache; want none", n)
	}
	a.synced = func(string, string) bool { return true }
	if got, err := a.get(context.Background(), "acme"); err != nil || got.ClusterID != "c1" {
		t.Fatalf("the first request after the sync: %v; want the dependencies", err)
	}
	if c := w.Commits(); len(c) != 1 || c[0].Repo.Owner != "acme" || !reflect.DeepEqual(c[0].Paths, []string{"intent/applications/site.yaml"}) {
		t.Fatalf("commits %+v; want the adoption of acme alone, made by its request", c)
	}
}

func TestApplicationIntentPassesOnTheErrorOfTheDependencies(t *testing.T) {
	a, _, _ := adoptionFixture(t, true)
	a.deps = func() (intent.Deps, error) { return intent.Deps{}, errors.New("the informer cache is not started") }
	_, err := a.get(context.Background(), "acme")
	if _, refusal := intent.Refusal(err); err == nil || errors.Is(err, intent.ErrNotReady) || refusal["error"] == "intent-not-ready" {
		t.Fatalf("get: %v; want the error of the dependencies", err)
	}
	if _, err := intent.Ready(context.Background(), a.get, "acme"); !errors.Is(err, intent.ErrNotConfigured) {
		t.Fatalf("Ready: %v; want intent.ErrNotConfigured", err)
	}
}

// An Organization whose repository does not exist at start is not adopted:
// its routes answer 503 intent-not-ready while the other's are open, and its
// first call after the repository exists adopts it and is served.
func TestApplicationIntentAdoptsAnOrganizationOnceItsRepositoryExists(t *testing.T) {
	a, w, noGlobex := adoptionFixture(t, true)
	noGlobex.Store(true)
	a.start(context.Background())
	if _, err := a.get(context.Background(), "acme"); err != nil {
		t.Fatalf("get acme: %v; want the dependencies", err)
	}
	if _, err := a.get(context.Background(), "globex"); !errors.Is(err, intent.ErrNotReady) {
		t.Fatalf("get globex without its repository: %v; want intent.ErrNotReady", err)
	}
	noGlobex.Store(false)
	if _, err := a.get(context.Background(), "globex"); err != nil {
		t.Fatalf("get globex once its repository exists: %v", err)
	}
	if c := w.Commits(); len(c) != 2 || c[1].Repo.Owner != "globex" || !reflect.DeepEqual(c[1].Paths, []string{"intent/applications/shop.yaml"}) {
		t.Fatalf("commits %+v; want the adoption of acme, then that of globex", c)
	}
}

// failOwner refuses every commit to the repositories of owner while fail is true.
type failOwner struct {
	*fake.Writer
	owner string
	fail  *atomic.Bool
}

func (g failOwner) Commit(ctx context.Context, c gitwrite.Change) (gitwrite.Result, error) {
	if c.Repo.Owner == g.owner && g.fail.Load() {
		return gitwrite.Result{}, errors.New("the Git of " + g.owner + " refuses the commit")
	}
	return g.Writer.Commit(ctx, c)
}

// The pass a catalyst-api start runs (setK8sCache, then start) removes the
// retired files of every Organization. A removal that fails for one
// Organization does not stop the pass for the others, leaves that
// Organization not adopted, and the next start makes it.
func TestApplicationIntentRetriesAFailedRemovalAtTheNextStart(t *testing.T) {
	a, w, _ := adoptionFixture(t, true)
	fail := &atomic.Bool{}
	fail.Store(true)
	d, _ := a.deps()
	d.Git = failOwner{w, "acme", fail}
	a.deps = func() (intent.Deps, error) { return d, nil }
	var retired []string
	for _, n := range intent.RetiringApplications {
		retired = append(retired, intent.ApplicationPath(n))
		for _, o := range []string{"acme", "globex"} {
			w.Put(intent.TenantRepo(o), intent.ApplicationPath(n), []byte("kind: Application\n"))
		}
	}
	a.start(context.Background())
	c := w.Commits()
	if len(c) != 1 || c[0].Repo.Owner != "globex" || !reflect.DeepEqual(c[0].Paths, append([]string{"intent/applications/shop.yaml"}, retired...)) {
		t.Fatalf("commits %+v; want the one of globex, its adoption with the removal of its retired files, acme's refused", c)
	}
	if a.isAdopted("acme") || !a.isAdopted("globex") {
		t.Fatalf("adopted acme %v, globex %v; want acme left for the next start, globex adopted", a.isAdopted("acme"), a.isAdopted("globex"))
	}
	fail.Store(false)
	next := &applicationIntent{deps: a.deps, list: a.list, synced: a.synced, log: a.log, run: make(chan struct{}, 1)}
	next.start(context.Background())
	c = w.Commits()
	if len(c) != 2 || c[1].Repo.Owner != "acme" || !reflect.DeepEqual(c[1].Paths, append([]string{"intent/applications/site.yaml"}, retired...)) {
		t.Fatalf("commits %+v; want the next start to make the adoption and the removal of acme", c)
	}
	for _, p := range retired {
		if _, _, err := w.Read(context.Background(), gitwrite.OrgIntent("acme"), intent.TenantRepo("acme"), p); !errors.Is(err, gitwrite.ErrNotFound) {
			t.Fatalf("%s of acme after the next start: %v; want it removed", p, err)
		}
	}
}

// ── CTL-174: the platform placement ───────────────────────────────────

// slotRelease is a HelmRelease of the kit in flux-system; with key it reads
// that key of the platform placement.
func slotRelease(name, key string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": "helm.toolkit.fluxcd.io/v2", "kind": "HelmRelease",
		"metadata": map[string]interface{}{"name": name, "namespace": "flux-system"}, "spec": map[string]interface{}{}}}
	if key != "" {
		u.Object["spec"] = map[string]interface{}{"valuesFrom": []interface{}{
			map[string]interface{}{"kind": "Secret", "name": "object-storage", "valuesKey": "s3-bucket", "targetPath": "backup.bucket"},
			map[string]interface{}{"kind": "ConfigMap", "name": "platform-placement", "valuesKey": key, "optional": true}}}
	}
	return u
}

// platformFixture is adoptionFixture whose cache also holds the chart-seeded
// Application harbor/harbor of HelmRelease bp-harbor and the HelmReleases
// bp-harbor and bp-gitea, which read the platform placement, and bp-kyverno,
// which does not.
func platformFixture(t *testing.T) (*applicationIntent, *fake.Writer) {
	t.Helper()
	a, w, _ := adoptionFixture(t, true)
	harbor := liveApp("harbor", "harbor", map[string]string{intent.BootstrapOwnedLabel: "true"})
	_ = unstructured.SetNestedField(harbor.Object, map[string]interface{}{"name": "bp-harbor", "namespace": "flux-system"}, "spec", "helmRelease")
	_ = unstructured.SetNestedField(harbor.Object, "singleton", "spec", "placement")
	list := a.list
	a.list = func(clusterID, kind string) ([]*unstructured.Unstructured, error) {
		items, err := list(clusterID, kind)
		switch kind {
		case "application":
			items = append(items, harbor)
		case "helmrelease":
			items = append(items, slotRelease("bp-harbor", "bp-harbor.yaml"), slotRelease("bp-gitea", "bp-gitea.yaml"), slotRelease("bp-kyverno", ""))
		}
		return items, err
	}
	return a, w
}

// The start exports the platform placement after the adoption: the key of
// each HelmRelease that reads one, the live chart-seeded Application's
// placement in the key of the HelmRelease that renders it. A request for the
// platform's dependencies adopts no Organization.
func TestApplicationIntentExportsThePlatformPlacementAfterAdoption(t *testing.T) {
	a, w := platformFixture(t)
	if d, err := a.get(context.Background(), intent.PlatformOrg); err != nil || d.ClusterID != "c1" || len(w.Commits()) != 0 {
		t.Fatalf("the platform's dependencies: %v, %d commits; want them, and no Organization adopted", err, len(w.Commits()))
	}
	a.start(context.Background())
	c := w.Commits()
	if len(c) != 3 || c[0].Repo.Owner != "acme" || c[1].Repo.Owner != "globex" || c[2].Repo.Owner+"/"+c[2].Repo.Name != "openova/sovereign-regions" ||
		!reflect.DeepEqual(c[2].Paths, []string{"clusters/t1.omani.works/intent/platform/placement.yaml"}) {
		t.Fatalf("commits %+v; want the two adoptions, then the platform placement", c)
	}
	b, _, err := w.Read(context.Background(), gitwrite.FleetIntent("t1.omani.works"), intent.OfferRepo, intent.PlacementPath("t1.omani.works"))
	if err != nil {
		t.Fatal(err)
	}
	cm := map[string]interface{}{}
	if err := yaml.Unmarshal(b, &cm); err != nil {
		t.Fatal(err)
	}
	want := map[string]interface{}{
		"bp-harbor.yaml": "bootstrapOwned:\n  intent:\n    placement: singleton\n    regions:\n    - rgn-a\n",
		"bp-gitea.yaml":  "bootstrapOwned:\n  intent: {}\n",
	}
	if !reflect.DeepEqual(cm["data"], want) {
		t.Fatalf("data %v; want %v", cm["data"], want)
	}
}

// The platform's dependencies wait for the HelmReleases of the cache too:
// which HelmRelease reads which key is read there.
func TestApplicationIntentPlatformWaitsForTheHelmReleases(t *testing.T) {
	a, _ := platformFixture(t)
	a.synced = func(_, kind string) bool { return kind != "helmrelease" }
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	if _, err := a.get(ctx, intent.PlatformOrg); !errors.Is(err, intent.ErrNotReady) {
		t.Fatalf("the platform's dependencies before the HelmReleases synced: %v; want intent.ErrNotReady", err)
	}
	if _, err := a.get(context.Background(), "acme"); err != nil {
		t.Fatalf("an Organization's dependencies: %v; want them without the HelmReleases", err)
	}
}

// flakyGit fails the first fails commits with gitwrite.ErrUnavailable.
type flakyGit struct {
	*fake.Writer
	fails *atomic.Int32
}

func (g flakyGit) Commit(ctx context.Context, c gitwrite.Change) (gitwrite.Result, error) {
	if g.fails.Add(-1) >= 0 {
		return gitwrite.Result{}, gitwrite.ErrUnavailable
	}
	return g.Writer.Commit(ctx, c)
}

// The export is tried again while Git is unavailable, stops at once on a
// refusal no new try can change, and ends with the context.
func TestApplicationIntentExportTriesAgainUntilGitTakesIt(t *testing.T) {
	a, w := platformFixture(t)
	fails := &atomic.Int32{}
	fails.Store(2)
	d, _ := a.deps()
	d.Git = flakyGit{w, fails}
	a.deps = func() (intent.Deps, error) { return d, nil }
	if err := a.exportPlacement(context.Background(), time.Millisecond, 4*time.Millisecond); err != nil || fails.Load() >= 0 || len(w.Commits()) != 1 {
		t.Fatalf("export: %v, %d failures left, %d commits; want nil after two failed tries and one commit", err, fails.Load(), len(w.Commits()))
	}
	d.FQDN = "a/b"
	if err := a.exportPlacement(context.Background(), time.Hour, time.Hour); !errors.Is(err, intent.ErrInvalid) {
		t.Fatalf("export with FQDN a/b: %v; want intent.ErrInvalid at once", err)
	}
	a, w = platformFixture(t)
	fails.Store(1 << 20)
	d, _ = a.deps()
	d.Git = flakyGit{w, fails}
	a.deps = func() (intent.Deps, error) { return d, nil }
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := a.exportPlacement(ctx, time.Millisecond, 4*time.Millisecond); !errors.Is(err, context.DeadlineExceeded) || len(w.Commits()) != 0 {
		t.Fatalf("export while Git stays unavailable: %v, %d commits; want the context's end and no commit", err, len(w.Commits()))
	}
}
