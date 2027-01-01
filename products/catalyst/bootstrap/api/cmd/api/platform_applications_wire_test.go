package main

import (
	"context"
	"io"
	"log/slog"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handler"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

const wireAppDir = "clusters/t1.omani.works/intent/platform/applications"

// spineFixture is one Sovereign whose HelmReleases, synced caches and commits a
// test sets while the registration runs.
type spineFixture struct {
	emptyCache
	w      *fake.Writer
	fail   atomic.Bool
	tries  atomic.Int32
	events chan intent.CacheEvent
	after  chan struct{}

	mu       sync.Mutex
	releases []*unstructured.Unstructured
	unsynced string
}

func (s *spineFixture) Watch(clusterID, kind string) (<-chan intent.CacheEvent, func()) {
	if clusterID != "c1" || kind != "helmrelease" {
		return s.emptyCache.Watch(clusterID, kind)
	}
	return s.events, func() {}
}

// Commit counts a try and fails it while fail is set.
func (s *spineFixture) Commit(ctx context.Context, c gitwrite.Change) (gitwrite.Result, error) {
	s.tries.Add(1)
	return failingCommit{s.w, &s.fail}.Commit(ctx, c)
}

// spineGit is the fake repository with the commits of its fixture.
type spineGit struct {
	*fake.Writer
	s *spineFixture
}

func (g spineGit) Commit(ctx context.Context, c gitwrite.Change) (gitwrite.Result, error) {
	return g.s.Commit(ctx, c)
}

// newSpineFixture is a Sovereign with synced caches, a committed control plane
// and no HelmRelease.
func newSpineFixture(t *testing.T) *spineFixture {
	t.Helper()
	controlPlaneEnv(t, `[{"cloudRegion":"fsn1"}]`, "hetzner")
	s := &spineFixture{w: fake.New(), events: make(chan intent.CacheEvent), after: make(chan struct{})}
	t.Cleanup(s.w.Close)
	close(s.after)
	return s
}

// release adds a HelmRelease to the cache.
func (s *spineFixture) release(ns, name string) {
	u := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "helm.toolkit.fluxcd.io/v2", "kind": "HelmRelease",
		"metadata": map[string]interface{}{"name": name, "namespace": ns},
	}}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.releases = append(s.releases, u)
}

// notSynced names the one kind whose informer has not synced, "" for none.
func (s *spineFixture) notSynced(kind string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.unsynced = kind
}

// process starts the registration as a new process of the API does and ends it
// with the returned function, at the latest with the test.
func (s *spineFixture) process(t *testing.T) (stop func()) {
	t.Helper()
	p := &platformApplications{
		deps: func() (intent.Deps, error) {
			return intent.Deps{Git: spineGit{s.w, s}, Cache: s, ClusterID: "c1", FQDN: "t1.omani.works", SyncWait: 10 * time.Second}, nil
		},
		list: func(_, _ string) ([]*unstructured.Unstructured, error) {
			s.mu.Lock()
			defer s.mu.Unlock()
			return append([]*unstructured.Unstructured(nil), s.releases...), nil
		},
		synced: func(clusterID, kind string) bool {
			s.mu.Lock()
			defer s.mu.Unlock()
			return clusterID == "c1" && kind != s.unsynced
		},
		render:     handler.PlatformApplications,
		after:      s.after,
		retryFirst: 10 * time.Millisecond,
		retryMax:   40 * time.Millisecond,
		log:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		handled:    map[string]bool{},
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.start(ctx)
	}()
	stop = func() {
		cancel()
		<-done
	}
	t.Cleanup(stop)
	return stop
}

// event tells the registration that a HelmRelease changed. It returns once the
// loop has taken it; a second one returns once the pass of the first is over.
func (s *spineFixture) event(t *testing.T) {
	t.Helper()
	select {
	case s.events <- intent.CacheEvent{Type: "MODIFIED", Object: &unstructured.Unstructured{}}:
	case <-time.After(5 * time.Second):
		t.Fatal("the registration takes no event of a HelmRelease")
	}
}

// paths are the paths of the commits, in their order.
func paths(commits []fake.Commit) []string {
	var out []string
	for _, c := range commits {
		out = append(out, c.Paths...)
	}
	return out
}

func TestPlatformApplicationsAreCommittedOnceTheirReleaseIsPresent(t *testing.T) {
	s := newSpineFixture(t)
	s.release("flux-system", "bp-gitea")
	s.release("acme", "bp-harbor") // an Organization's own release is no component of the spine
	s.release("flux-system", "bp-grafana")
	s.process(t)
	want := []string{wireAppDir + "/platform-gitea.yaml"}
	if got := paths(waitCommits(t, s.w, 1)); !reflect.DeepEqual(got, want) {
		t.Fatalf("committed %v; want %v", got, want)
	}

	s.release("flux-system", "bp-keycloak")
	s.event(t)
	want = append(want, wireAppDir+"/platform-keycloak.yaml")
	if got := paths(waitCommits(t, s.w, 2)); !reflect.DeepEqual(got, want) {
		t.Fatalf("after the event of a new release: committed %v; want %v", got, want)
	}
	s.event(t)
	s.event(t)
	waitCommits(t, s.w, 2)
}

func TestPlatformApplicationsWaitForTheSyncedCache(t *testing.T) {
	for _, kind := range []string{"application", "helmrelease", "environment", "organization"} {
		t.Run(kind, func(t *testing.T) {
			s := newSpineFixture(t)
			s.release("flux-system", "bp-gitea")
			s.notSynced(kind)
			s.process(t)
			time.Sleep(300 * time.Millisecond) // WaitForCacheSync looks every 100 ms
			if n := s.tries.Load(); n != 0 {
				t.Fatalf("%d commits while the cache %s is not synced; want none", n, kind)
			}
			s.notSynced("")
			waitCommits(t, s.w, 1)
		})
	}
	t.Run("the control plane", func(t *testing.T) {
		s := newSpineFixture(t)
		s.after = make(chan struct{})
		s.release("flux-system", "bp-gitea")
		s.process(t)
		time.Sleep(300 * time.Millisecond)
		if n := s.tries.Load(); n != 0 {
			t.Fatalf("%d commits before the control plane is committed; want none", n)
		}
		close(s.after)
		waitCommits(t, s.w, 1)
	})
}

func TestPlatformApplicationsStartUpRetriesAFailedCommit(t *testing.T) {
	s := newSpineFixture(t)
	s.fail.Store(true)
	s.release("flux-system", "bp-gitea")
	s.process(t)
	for deadline := time.Now().Add(5 * time.Second); s.tries.Load() < 3; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d tries of a commit that fails; want one after another, with no event", s.tries.Load())
		}
	}
	waitCommits(t, s.w, 0)
	s.fail.Store(false)
	waitCommits(t, s.w, 1)
}

func TestADeletedPlatformApplicationIsNotCommittedAgainInTheSameProcess(t *testing.T) {
	s := newSpineFixture(t)
	s.release("flux-system", "bp-gitea")
	stop := s.process(t)
	first := waitCommits(t, s.w, 1)[0]
	path := wireAppDir + "/platform-gitea.yaml"
	if _, err := s.w.Commit(context.Background(), gitwrite.Change{
		Scope: gitwrite.FleetIntent("t1.omani.works"), Repo: first.Repo,
		Files:   []gitwrite.FileChange{{Path: path, Op: gitwrite.OpDelete}},
		Summary: "delete the Application platform-gitea", ChangeID: gitwrite.NewChangeID(), Via: gitwrite.ViaAPI,
	}); err != nil {
		t.Fatal(err)
	}
	s.event(t)
	s.event(t)
	s.event(t)
	waitCommits(t, s.w, 2)

	// The next process registers it again: its HelmRelease still runs.
	stop()
	s.process(t)
	if got := waitCommits(t, s.w, 3)[2].Paths; !reflect.DeepEqual(got, []string{path}) {
		t.Fatalf("the next process committed %v; want %s", got, path)
	}
}
