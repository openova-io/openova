package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// liveOrg is a live Organization of the cache, with labels.
func liveOrg(name string, labels map[string]string) *unstructured.Unstructured {
	u := org(name)
	u.Object["spec"] = map[string]interface{}{"slug": name, "displayName": name, "kind": "customer", "tier": "org", "billingMode": "real"}
	u.SetLabels(labels)
	return u
}

// failingCommit is a fake Git whose commits fail while fail is true.
type failingCommit struct {
	*fake.Writer
	fail *atomic.Bool
}

func (g failingCommit) Commit(ctx context.Context, c gitwrite.Change) (gitwrite.Result, error) {
	if g.fail.Load() {
		return gitwrite.Result{}, gitwrite.ErrUnavailable
	}
	return g.Writer.Commit(ctx, c)
}

// orgAdoptionFixture is an organizationIntent over a fake Git with the live
// Organizations acme and the Sovereign's own sov; synced says whether the
// cache of Organizations has synced, fail whether a commit fails.
func orgAdoptionFixture(t *testing.T, synced bool) (*organizationIntent, *fake.Writer, *atomic.Bool) {
	t.Helper()
	w, fail := fake.New(), &atomic.Bool{}
	t.Cleanup(w.Close)
	d := intent.Deps{Git: failingCommit{w, fail}, Cache: emptyCache{}, ClusterID: "c1", FQDN: "t1.omani.works", SyncWait: 10 * time.Second}
	return &organizationIntent{
		deps: func() (intent.Deps, error) { return d, nil },
		list: func(clusterID, kind string) ([]*unstructured.Unstructured, error) {
			if clusterID != "c1" || kind != "organization" {
				return nil, errors.New("unknown cluster or kind " + clusterID + "/" + kind)
			}
			return []*unstructured.Unstructured{liveOrg("acme", nil), liveOrg("sov", map[string]string{intent.PlatformScopeLabel: "platform"})}, nil
		},
		synced: func(clusterID, kind string) bool {
			return synced && clusterID == "c1" && (kind == "organization" || kind == "useraccess")
		},
		log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		run: make(chan struct{}, 1),
	}, w, fail
}

// The Organization routes stay closed while the informer of UserAccess has not
// synced: a create commits the owners' grants, which must not reach the folder
// before the cluster serves the kind.
func TestOrganizationIntentWaitsForTheUserAccessInformer(t *testing.T) {
	o, w, _ := orgAdoptionFixture(t, true)
	o.synced = func(clusterID, kind string) bool { return clusterID == "c1" && kind == "organization" }
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := o.get(ctx); !errors.Is(err, intent.ErrNotReady) {
		t.Fatalf("get with UserAccess not synced: %v; want ErrNotReady", err)
	}
	if n := len(w.Commits()); n != 0 {
		t.Fatalf("%d commits with UserAccess not synced; want none", n)
	}
}

// The routes answer 503 intent-not-ready while the cache of Organizations has
// not synced; the start adoption, once it has, commits the file of every live
// Organization but the Sovereign's own in one commit and opens the routes.
func TestOrganizationIntentAdoptsTheOrganizationsThenOpensTheRoutes(t *testing.T) {
	o, w, _ := orgAdoptionFixture(t, false)
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	_, err := o.get(ctx)
	if status, body := intent.Refusal(err); !errors.Is(err, intent.ErrNotReady) || status != 503 || body["error"] != "intent-not-ready" {
		t.Fatalf("get on an unsynced cache: %v (%d %v); want 503 intent-not-ready", err, status, body)
	}
	if n := len(w.Commits()); n != 0 {
		t.Fatalf("%d commits from an unsynced cache; want none", n)
	}
	o.synced = func(string, string) bool { return true }
	o.start(context.Background())
	c := w.Commits()
	if len(c) != 1 || c[0].Repo.Owner != "openova" || c[0].Repo.Name != "sovereign-regions" ||
		!reflect.DeepEqual(c[0].Paths, []string{"clusters/t1.omani.works/intent/organizations/acme.yaml"}) ||
		!strings.HasPrefix(c[0].Message, "Adopt existing Organizations\n") {
		t.Fatalf("commits %+v; want the adoption of acme alone (the Sovereign's own left out)", c)
	}
	if d, err := o.get(context.Background()); err != nil || d.ClusterID != "c1" {
		t.Fatalf("get after the adoption: %v; want the dependencies", err)
	}
	o.adopt(context.Background())
	if n := len(w.Commits()); n != 1 {
		t.Fatalf("after a second adoption %d commits; want still 1", n)
	}
}

// A failed adoption leaves the routes closed; the next request adopts again
// and is served.
func TestOrganizationIntentAdoptsAgainOnTheNextRequestAfterAFailure(t *testing.T) {
	o, w, fail := orgAdoptionFixture(t, true)
	fail.Store(true)
	o.start(context.Background())
	if _, err := o.get(context.Background()); !errors.Is(err, intent.ErrNotReady) {
		t.Fatalf("get while the commit fails: %v; want intent.ErrNotReady", err)
	}
	fail.Store(false)
	if _, err := o.get(context.Background()); err != nil {
		t.Fatalf("get once the commit succeeds: %v; want the dependencies", err)
	}
	if c := w.Commits(); len(c) != 1 || !reflect.DeepEqual(c[0].Paths, []string{"clusters/t1.omani.works/intent/organizations/acme.yaml"}) {
		t.Fatalf("commits %+v; want the one adoption made by the request", c)
	}
}

func TestOrganizationIntentPassesOnTheErrorOfTheDependencies(t *testing.T) {
	o, _, _ := orgAdoptionFixture(t, true)
	o.deps = func() (intent.Deps, error) { return intent.Deps{}, errors.New("the informer cache is not started") }
	_, err := o.get(context.Background())
	if err == nil || errors.Is(err, intent.ErrNotReady) {
		t.Fatalf("get: %v; want the error of the dependencies", err)
	}
	if _, err := intent.OrganizationsReady(context.Background(), o.get); !errors.Is(err, intent.ErrNotConfigured) {
		t.Fatalf("OrganizationsReady: %v; want intent.ErrNotConfigured", err)
	}
}
