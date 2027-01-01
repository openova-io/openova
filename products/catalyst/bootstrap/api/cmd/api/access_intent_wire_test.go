package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kfake "k8s.io/client-go/kubernetes/fake"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handler"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

func liveGrant(name string, owned bool) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": "access.openova.io/v1alpha1", "kind": "UserAccess",
		"spec": map[string]interface{}{"user": map[string]interface{}{"keycloakSubject": name}, "sovereignRef": "t1"}}}
	u.SetName(name)
	if owned {
		u.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: "orgs.openova.io/v1", Kind: "Organization", Name: "acme", UID: "u1"}})
	}
	return u
}

// The access routes answer 503 until the informer of UserAccess has synced;
// then the first request adopts catalyst-api's grants in one commit, leaving
// the organization-controller's out, and no later request or start commits
// again.
func TestAccessIntentAdoptsTheGrantsOnceThenServes(t *testing.T) {
	w := fake.New()
	t.Cleanup(w.Close)
	d := intent.Deps{Git: w, Cache: emptyCache{}, ClusterID: "c1", FQDN: "t1.omani.works", SyncWait: time.Second}
	synced := &atomic.Bool{}
	a := &accessIntent{
		deps: func() (intent.Deps, error) { return d, nil },
		list: func(clusterID, kind string) ([]*unstructured.Unstructured, error) {
			if clusterID != "c1" || kind != "useraccess" {
				return nil, errors.New("listed " + clusterID + "/" + kind)
			}
			return []*unstructured.Unstructured{liveGrant("rbac-alice", false), liveGrant("acme-ceo", true)}, nil
		},
		synced: func(clusterID, kind string) bool { return clusterID == "c1" && kind == "useraccess" && synced.Load() },
		log:    slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	ctx := context.Background()
	if _, err := a.get(ctx); !errors.Is(err, intent.ErrNotReady) || len(w.Commits()) != 0 {
		t.Fatalf("before the sync: err = %v, %d commits; want ErrNotReady and none", err, len(w.Commits()))
	}
	synced.Store(true)
	for i := 0; i < 2; i++ {
		if got, err := a.get(ctx); err != nil || got.ClusterID != "c1" {
			t.Fatalf("get %d = %+v, %v", i, got, err)
		}
	}
	a.start(ctx)
	commits := w.Commits()
	want := []string{"clusters/t1.omani.works/intent/access/rbac-alice.yaml"}
	if len(commits) != 1 || !strings.HasPrefix(commits[0].Message, "Adopt existing access grants") || !reflect.DeepEqual(commits[0].Paths, want) {
		t.Fatalf("commits = %+v; want one adoption of %v", commits, want)
	}
}

// liveCache holds the live grants of the test by name.
type liveCache struct {
	emptyCache
	mu   sync.Mutex
	objs map[string]*unstructured.Unstructured
}

func (c *liveCache) Get(_, kind, _, name string) *unstructured.Unstructured {
	c.mu.Lock()
	defer c.mu.Unlock()
	if o := c.objs[name]; kind == "useraccess" && o != nil {
		return o.DeepCopy()
	}
	return nil
}

// The adoption at start commits and does not wait for Flux; a revoke of an
// adopted grant before the live grant carries the adoption's change is not
// ready and commits nothing (Flux could fetch both commits as one revision
// and never prune the grant); once it carries the change, the revoke commits.
func TestAccessIntentRevokeWaitsUntilFluxAppliesTheAdoptionAtStart(t *testing.T) {
	w := fake.New()
	t.Cleanup(w.Close)
	c := &liveCache{objs: map[string]*unstructured.Unstructured{"rbac-alice": liveGrant("rbac-alice", false)}}
	d := intent.Deps{Git: w, Cache: c, ClusterID: "c1", FQDN: "t1.omani.works", SyncWait: 50 * time.Millisecond}
	a := &accessIntent{deps: func() (intent.Deps, error) { return d, nil },
		list: func(string, string) ([]*unstructured.Unstructured, error) {
			return []*unstructured.Unstructured{liveGrant("rbac-alice", false)}, nil
		},
		synced: func(string, string) bool { return true }, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	ctx := context.Background()
	a.start(ctx)
	got, err := a.get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := intent.DeleteAccess(ctx, got, "rbac-alice", gitwrite.Identity{}, gitwrite.ViaAPI); !errors.Is(err, intent.ErrNotReady) || len(w.Commits()) != 1 {
		t.Fatalf("a revoke before the adoption is applied: err = %v, %d commits; want ErrNotReady and the adoption alone", err, len(w.Commits()))
	}
	b, _, err := w.Read(ctx, gitwrite.FleetIntent(d.FQDN), intent.OfferRepo, intent.AccessPath(d.FQDN, "rbac-alice"))
	file := &unstructured.Unstructured{}
	if err == nil {
		err = yaml.Unmarshal(b, &file.Object)
	}
	if err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	c.objs["rbac-alice"] = file // Flux applies the adoption
	c.mu.Unlock()
	if _, err := intent.DeleteAccess(ctx, got, "rbac-alice", gitwrite.Identity{}, gitwrite.ViaAPI); err != nil || len(w.Commits()) != 2 {
		t.Fatalf("a revoke once the adoption is applied: err = %v, %d commits; want the revoke committed", err, len(w.Commits()))
	}
}

func TestAccessIntentPassesOnTheErrorOfTheDependencies(t *testing.T) {
	boom := errors.New("intent: CATALYST_OPENBAO_ADDR is empty")
	a := &accessIntent{deps: func() (intent.Deps, error) { return intent.Deps{}, boom }}
	if _, err := a.get(context.Background()); !errors.Is(err, boom) || errors.Is(err, intent.ErrNotReady) {
		t.Fatalf("err = %v; want the dependencies' own error", err)
	}
}

// TestSetK8sCacheWiresTheAccessRoutesAndStartsTheWriter: the start-up line of
// main that wires the cluster cache into the handler also starts the access
// writer and the owner's seed over the intent dependencies of the Application
// routes, and wires the access routes of the handler to the writer. Once
// the informer of UserAccess of this Sovereign's cluster has synced, the
// writer adopts the live grant of catalyst-api into its file with no request
// and no seed to trigger it (OPERATOR_EMAIL empty); with OPERATOR_EMAIL set,
// the owner's grant is committed too; a grant made through a route is a commit.
func TestSetK8sCacheWiresTheAccessRoutesAndStartsTheWriter(t *testing.T) {
	controlPlaneEnv(t, `[{"cloudRegion":"fsn1"}]`, "hetzner")
	bao := httptest.NewServer(http.HandlerFunc(fleetRobotBao)) // the fleet robot's token (CTL-126)
	t.Cleanup(bao.Close)
	saToken := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(saToken, []byte("sa-jwt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	prior := robotTokenFile
	robotTokenFile = saToken
	t.Cleanup(func() { robotTokenFile = prior })
	for _, c := range []struct{ email, path string }{
		{"", "clusters/t1.omani.works/intent/access/rbac-alice.yaml"},
		{"owner@example.org", "clusters/t1.omani.works/intent/access/useraccess-owner-owner-at-example-org.yaml"},
	} {
		g := &giteaCommits{files: map[string][]byte{}}
		srv := httptest.NewServer(g)
		t.Cleanup(srv.Close)
		for k, v := range map[string]string{
			"OPERATOR_EMAIL":              c.email,
			"CATALYST_SELF_DEPLOYMENT_ID": "",
			"CATALYST_GITEA_URL":          srv.URL,
			"CATALYST_OPENBAO_ADDR":       bao.URL,
			"CATALYST_INTENT_SYNC_WAIT":   "1s",
			"CATALYST_DEPLOYMENTS_DIR":    t.TempDir(),
		} {
			t.Setenv(k, v)
		}
		reg, listKinds := k8scache.NewRegistry(), map[schema.GroupVersionResource]string{}
		for _, k := range k8scache.DefaultKinds {
			if k.Name == "useraccess" {
				if err := reg.Add(k); err != nil {
					t.Fatal(err)
				}
				listKinds[k.GVR] = "UserAccessList"
			}
		}
		if len(listKinds) != 1 {
			t.Fatalf("the default kinds hold %d of useraccess; want 1", len(listKinds))
		}
		log := slog.New(slog.NewTextHandler(io.Discard, nil))
		f, err := k8scache.NewFactory(k8scache.Config{Logger: log, Registry: reg, Clusters: []k8scache.ClusterRef{{
			ID:            "sovereign-t1.omani.works",
			DynamicClient: dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), listKinds, liveGrant("rbac-alice", false)),
			CoreClient:    kfake.NewSimpleClientset(),
		}}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(f.Stop)
		if err := f.Start(context.Background()); err != nil {
			t.Fatal(err)
		}

		h := handler.NewWithJobsStore(log, nil) // a handler with a logger and nothing else
		setK8sCache(testServer(t), log, h, nil, nil, f, k8scache.NewSARCache(), "")

		deadline := time.Now().Add(30 * time.Second)
		for g.file(c.path) == nil {
			if time.Now().After(deadline) {
				t.Fatalf("OPERATOR_EMAIL %q: after 30s no commit holds %s: the access writer or the owner's seed is not started", c.email, c.path)
			}
			time.Sleep(20 * time.Millisecond)
		}
		// The routes of h are wired to the writer: a grant made through
		// POST .../admin/user-access is a commit of its file (202: nothing
		// applies it here).
		rec, rctx := httptest.NewRecorder(), chi.NewRouteContext()
		rctx.URLParams.Add("depId", "self")
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"name":"rbac-wired","spec":{"user":{"keycloakSubject":"wired"},`+
			`"sovereignRef":"t1","applications":[{"app":"wordpress","role":"viewer","namespaces":["acme-dev"]}]}}`))
		h.CreateUserAccess(rec, req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx)))
		if wired := "clusters/t1.omani.works/intent/access/rbac-wired.yaml"; rec.Code != http.StatusAccepted || g.file(wired) == nil {
			t.Fatalf("OPERATOR_EMAIL %q: POST user-access answered %d %s, file %s committed: %v; want 202 and the file: the routes are not wired to the writer",
				c.email, rec.Code, rec.Body, wired, g.file(wired) != nil)
		}
	}
}
