package meter

// Tests of rule 7, the stopped Organization (organizations.go). The handler test adds objects
// to the store of the rig of meter_test.go; the informer tests run WatchOrganizations against
// the fake dynamic client of client-go.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
)

// noOrgs is a view that knows no Organization.
func noOrgs() OrgStore { return OrgStore{Store: cache.NewStore(cache.MetaNamespaceKeyFunc)} }

// org is the Organization object name with the spec fields spec.
func org(name string, spec map[string]any) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{"apiVersion": "orgs.openova.io/v1", "kind": "Organization",
		"metadata": map[string]any{"name": name}, "spec": spec}}
}

// listed is the state of a meter whose Organization objects are listed (NewAdmin).
func listed() bool { return true }

func at(d time.Duration) string { return time.Now().Add(d).UTC().Format(time.RFC3339) }

// TestStoppedOrganization sends a request of acme beside the suspended Organization other.
func TestStoppedOrganization(t *testing.T) {
	for name, c := range map[string]struct {
		spec    map[string]any // nil: acme has no object
		stopped bool
	}{
		"suspended":       {map[string]any{"suspended": true}, true},
		"overage":         {map[string]any{"suspended": false, "overageStoppedUntil": at(time.Hour)}, true},
		"no object":       {nil, false},
		"no stop field":   {map[string]any{}, false},
		"suspended false": {map[string]any{"suspended": false}, false},
		"overage ended":   {map[string]any{"overageStoppedUntil": at(-time.Hour)}, false},
	} {
		t.Run(name, func(t *testing.T) {
			rg := newRig(t, http.StatusOK, "application/json", completion(usageWithCache))
			objs := []*unstructured.Unstructured{org("other", map[string]any{"suspended": true})}
			if c.spec != nil {
				objs = append(objs, org("acme", c.spec))
			}
			for _, o := range objs {
				if err := rg.orgs.Store.Add(o); err != nil {
					t.Fatal(err)
				}
			}
			status, body := rg.do("meter-simulation", "/v1/chat/completions", identityHeaders())
			evs := rg.pub.events()
			if !c.stopped {
				if status != http.StatusOK || rg.calls() != 1 || len(evs) != 1 || evs[0].Organization != "acme" {
					t.Fatalf("status %d, %d back-end requests, events %+v; want 200, 1 and one event of acme", status, rg.calls(), evs)
				}
				return
			}
			var e struct {
				Error struct{ Code string } `json:"error"`
			}
			if status != http.StatusForbidden || json.Unmarshal(body, &e) != nil || e.Error.Code != "organization_stopped" || rg.calls() != 0 || len(evs) != 0 {
				t.Fatalf("answer %d %s, %d back-end requests, %d events; want 403 organization_stopped, 0, 0", status, body, rg.calls(), len(evs))
			}
			rec, found := rg.handler.Ring().Get("req-0000001")
			if !found || rec.Organization != "acme" || rec.Status != StatusRejected || rec.HTTPStatus != http.StatusForbidden || rec.Published || rec.Event != nil {
				t.Fatalf("ring entry = %+v (found %v), want acme, rejected, 403, not published, no event", rec, found)
			}
		})
	}
}

func TestNewHandlerNeedsTheOrganizationView(t *testing.T) {
	_, err := NewHandler(Config{Backends: map[string]Backend{"meter-simulation": {Name: "simulation", URL: "http://127.0.0.1:1"}},
		Publisher: &fakePublisher{}, Source: testSource})
	if err == nil || !strings.Contains(err.Error(), "Organization") {
		t.Fatalf("NewHandler without Orgs = %v, want the error naming the Organization objects", err)
	}
}

func fakeOrgClient(objs ...runtime.Object) *dynamicfake.FakeDynamicClient {
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{OrganizationsResource: "OrganizationList"}, objs...)
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); !cond(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("after 5s: %s", what)
		}
	}
}

func TestWatchOrganizationsFollowsTheObjects(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client := fakeOrgClient(org("acme", map[string]any{"suspended": true}))
	// The fake client drops an event made before the informer watches, so the test waits for it.
	watching, once := make(chan struct{}), sync.Once{}
	client.PrependWatchReactor("organizations", func(a k8stesting.Action) (bool, watch.Interface, error) {
		w, err := client.Tracker().Watch(OrganizationsResource, a.GetNamespace())
		once.Do(func() { close(watching) })
		return true, w, err
	})
	view := WatchOrganizations(ctx, client)
	waitFor(t, "the Organization objects are not listed", view.Listed)
	if !view.Stopped("acme", time.Now()) {
		t.Fatal("acme is listed with spec.suspended true, and the view does not stop it")
	}
	select {
	case <-watching:
	case <-time.After(5 * time.Second):
		t.Fatal("after 5s the informer does not watch the Organization objects")
	}
	res := client.Resource(OrganizationsResource)
	if _, err := res.Update(ctx, org("acme", map[string]any{"suspended": false}), metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "acme is resumed and the view still stops it", func() bool { return !view.Stopped("acme", time.Now()) })
	if _, err := res.Create(ctx, org("beta", map[string]any{"overageStoppedUntil": at(time.Hour)}), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "beta is created stopped for overage and the view does not stop it", func() bool { return view.Stopped("beta", time.Now()) })
}

// A list that fails is no end: the view stays unlisted, the wait ends only with its context.
func TestWatchOrganizationsIsUnlistedWhileNoListSucceeds(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client := fakeOrgClient()
	client.PrependReactor("list", "organizations", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("the server could not find the requested resource")
	})
	view := WatchOrganizations(ctx, client)
	waitCtx, cancelWait := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancelWait()
	if view.WaitListed(waitCtx) || view.Listed() {
		t.Fatal("the view says the Organization objects are listed although no list succeeded")
	}
}

func TestReadyzIs503UntilTheOrganizationsAreListed(t *testing.T) {
	rg := newRig(t, http.StatusOK, "application/json", completion(usageWithCache))
	done := false
	admin := NewAdmin(rg.handler, &SpoolPublisher{SpoolDir: t.TempDir()}, func() bool { return done })
	if status, _ := adminGet(t, admin, "/readyz"); status != http.StatusServiceUnavailable {
		t.Fatalf("readyz before the first list = %d, want 503", status)
	}
	if status, _ := adminGet(t, admin, "/healthz"); status != http.StatusOK {
		t.Fatalf("healthz before the first list = %d, want 200", status)
	}
	done = true
	if status, _ := adminGet(t, admin, "/readyz"); status != http.StatusOK {
		t.Fatalf("readyz after the first list = %d, want 200", status)
	}
}
