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
