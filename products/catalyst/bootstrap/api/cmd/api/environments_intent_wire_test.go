package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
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

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kfake "k8s.io/client-go/kubernetes/fake"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitea"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handler"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

const wireEnvDir = "clusters/t1.omani.works/intent/environments"

// readyOrg is a live Organization whose vCluster the organization-controller
// reports ready (Ready True) or pending.
func readyOrg(name string, ready bool) *unstructured.Unstructured {
	u := liveOrg(name, nil)
	status, reason := "True", "Reconciled"
	if !ready {
		status, reason = "False", "VClusterPending"
	}
	u.Object["status"] = map[string]interface{}{
		"vcluster":   map[string]interface{}{"hostCluster": "t1.omani.works"},
		"conditions": []interface{}{map[string]interface{}{"type": "Ready", "status": status, "reason": reason}},
	}
	return u
}

// wireEnvironment is a live Environment of Organization org that a writer of
// the cluster created.
func wireEnvironment(name, org string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "catalyst.openova.io/v1", "kind": "Environment",
		"metadata": map[string]interface{}{"name": name},
		"spec": map[string]interface{}{"organizationRef": org, "envType": "prod", "placement": "single-region",
			"regions": []interface{}{map[string]interface{}{"provider": "huawei", "region": "mee"}}},
	}}
}

// wireControlPlane is the control plane handler.ControlPlaneIntent computes.
func wireControlPlane() (*unstructured.Unstructured, *unstructured.Unstructured, error) {
	o := liveOrg("t1-omani-works", map[string]string{intent.PlatformScopeLabel: "platform"})
	o.Object["spec"].(map[string]interface{})["sovereignRef"] = "t1.omani.works"
	e := wireEnvironment("t1-omani-works-cp", "t1-omani-works")
	return o, e, nil
}

// sweepCache is an ObjectCache whose Watch of Organizations is events.
type sweepCache struct {
	emptyCache
	events chan intent.CacheEvent
	closed atomic.Bool
}

func (c *sweepCache) Watch(clusterID, kind string) (<-chan intent.CacheEvent, func()) {
	if clusterID != "c1" || kind != "organization" {
		return emptyCache{}.Watch(clusterID, kind)
	}
	return c.events, func() { c.closed.Store(true) }
}

// envFixture is an environmentIntent over a fake Git whose commits fail
// while fail is true, over the live Organizations orgs (acme ready, beta
// pending) and the live Environment old-prod of Organization old.
func envFixture(t *testing.T) (*environmentIntent, *fake.Writer, *atomic.Bool, *sweepCache, func([]*unstructured.Unstructured)) {
	t.Helper()
	w, fail := fake.New(), &atomic.Bool{}
	t.Cleanup(w.Close)
	c := &sweepCache{events: make(chan intent.CacheEvent, 4)}
	d := intent.Deps{Git: failingCommit{w, fail}, Cache: c, ClusterID: "c1", FQDN: "t1.omani.works", SyncWait: 10 * time.Second}
	var mu sync.Mutex
	orgs := []*unstructured.Unstructured{readyOrg("acme", true), readyOrg("beta", false)}
	e := &environmentIntent{
		deps: func() (intent.Deps, error) { return d, nil },
		list: func(clusterID, kind string) ([]*unstructured.Unstructured, error) {
			mu.Lock()
			defer mu.Unlock()
			switch {
			case clusterID == "c1" && kind == "organization":
				return orgs, nil
			case clusterID == "c1" && kind == "environment":
				return []*unstructured.Unstructured{wireEnvironment("old-prod", "old")}, nil
			}
			return nil, errors.New("unknown cluster or kind " + clusterID + "/" + kind)
		},
		synced:       func(clusterID, kind string) bool { return clusterID == "c1" },
		controlPlane: wireControlPlane,
		provider:     "huawei",
		retryFirst:   10 * time.Millisecond,
		retryMax:     40 * time.Millisecond,
		log:          slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	set := func(next []*unstructured.Unstructured) {
		mu.Lock()
		defer mu.Unlock()
		orgs = next
	}
	return e, w, fail, c, set
}

// waitCommits waits up to five seconds until w holds n commits.
func waitCommits(t *testing.T, w *fake.Writer, n int) []fake.Commit {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for len(w.Commits()) < n && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	c := w.Commits()
	if len(c) != n {
		t.Fatalf("%d commits; want %d: %+v", len(c), n, c)
	}
	return c
}

// The first pass commits the control plane, then adopts the live
// Environments, then commits the Environment of the Organization whose
// vCluster is ready, each in its own commit; the pending one gets none.
func TestEnvironmentIntentCommitsTheControlPlaneAdoptsThenCommitsTheReadyOrganizations(t *testing.T) {
	e, w, _, _, _ := envFixture(t)
	if err := e.pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	c := w.Commits()
	want := [][]string{
		{"clusters/t1.omani.works/intent/organizations/t1-omani-works.yaml", wireEnvDir + "/t1-omani-works-cp.yaml"},
		{wireEnvDir + "/old-prod.yaml"},
		{wireEnvDir + "/acme-prod.yaml"},
	}
	if len(c) != len(want) {
		t.Fatalf("%d commits %+v; want %d", len(c), c, len(want))
	}
	for i, p := range want {
		if !reflect.DeepEqual(c[i].Paths, p) {
			t.Fatalf("commit %d changes %v; want %v", i, c[i].Paths, p)
		}
	}
	if !strings.HasPrefix(c[0].Message, "Commit the control-plane Organization and Environment\n") || !strings.HasPrefix(c[1].Message, "Adopt existing Environments\n") ||
		!strings.HasPrefix(c[2].Message, "Create Environment acme-prod\n") {
		t.Fatalf("commit summaries %q, %q, %q", c[0].Message, c[1].Message, c[2].Message)
	}
	// A second pass commits nothing: every file exists.
	if err := e.pass(context.Background()); err != nil || len(w.Commits()) != 3 {
		t.Fatalf("a second pass: %v, %d commits; want none new", err, len(w.Commits()))
	}
}

// A control plane this Sovereign's environment does not describe is logged
// and the pass goes on: the adoption and the Organizations' Environments are
// committed.
func TestEnvironmentIntentGoesOnWithoutAControlPlane(t *testing.T) {
	e, w, _, _, _ := envFixture(t)
	e.controlPlane = func() (*unstructured.Unstructured, *unstructured.Unstructured, error) {
		return nil, nil, errors.New("control plane: SOVEREIGN_FQDN is empty")
	}
	if err := e.pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	c := w.Commits()
	if len(c) != 2 || !reflect.DeepEqual(c[0].Paths, []string{wireEnvDir + "/old-prod.yaml"}) || !reflect.DeepEqual(c[1].Paths, []string{wireEnvDir + "/acme-prod.yaml"}) {
		t.Fatalf("commits %+v; want the adoption of old-prod, then acme-prod", c)
	}
}

// start waits for the caches of Organizations and Environments; a failed
// pass is tried again; then an Organization whose vCluster turns ready gets
// its Environment on the next event, and the watch ends with the context.
func TestEnvironmentIntentTriesAgainThenCommitsOnTheNextEvent(t *testing.T) {
	e, w, fail, c, set := envFixture(t)
	var orgsSynced atomic.Bool
	e.synced = func(clusterID, kind string) bool { return kind == "environment" || orgsSynced.Load() }
	if e.cacheSynced() {
		t.Fatal("cacheSynced with the Organizations not synced; want false")
	}
	orgsSynced.Store(true)
	fail.Store(true)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.start(ctx)
	}()
	time.Sleep(50 * time.Millisecond)
	if n := len(w.Commits()); n != 0 {
		t.Fatalf("%d commits while Git refuses; want none", n)
	}
	fail.Store(false) // the retry after environmentRetryFirst commits
	waitCommits(t, w, 3)

	set([]*unstructured.Unstructured{readyOrg("acme", true), readyOrg("beta", true)})
	c.events <- intent.CacheEvent{Type: "MODIFIED", Object: readyOrg("beta", true)}
	last := waitCommits(t, w, 4)[3]
	if !reflect.DeepEqual(last.Paths, []string{wireEnvDir + "/beta-prod.yaml"}) {
		t.Fatalf("the commit after the event changes %v; want beta-prod", last.Paths)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("start did not end with its context")
	}
	if !c.closed.Load() {
		t.Fatal("the watch of Organizations is still open after start ended")
	}
}

// One pass over a cache with an Organization whose owner has no grant file
// commits that grant, by the controller, whether or not the vCluster is
// ready; the next pass commits nothing. The pass starts only once the
// informer of UserAccess has synced.
func TestEnvironmentIntentCommitsTheGrantOfAnOwnerWithoutOne(t *testing.T) {
	e, w, _, _, set := envFixture(t)
	gamma := readyOrg("gamma", false)
	spec := gamma.Object["spec"].(map[string]interface{})
	spec["sovereignRef"] = "t1.omani.works"
	spec["owners"] = []interface{}{map[string]interface{}{"email": "ceo@gamma.test", "role": "owner"}}
	set([]*unstructured.Unstructured{gamma})
	e.synced = func(clusterID, kind string) bool { return clusterID == "c1" && kind != "useraccess" }
	if e.cacheSynced() {
		t.Fatal("cacheSynced with the UserAccess informer not synced; want false")
	}
	// An Organization of the cache without a file in Git (its file deleted, or
	// never committed) gets no grant: Git says who owns what.
	if err := e.pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := len(w.Commits()); n != 2 {
		t.Fatalf("%d commits for an Organization without a file; want the control plane and the adoption alone", n)
	}
	b, err := intent.Serialize(gamma)
	if err != nil {
		t.Fatal(err)
	}
	w.Put(intent.OfferRepo, intent.OrganizationPath("t1.omani.works", "gamma"), b)
	if err := e.pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	const grantPath = "clusters/t1.omani.works/intent/access/gamma-ceo-at-gamma-test.yaml"
	c := w.Commits()
	if len(c) != 3 || !reflect.DeepEqual(c[2].Paths, []string{grantPath}) ||
		!strings.HasPrefix(c[2].Message, "Grant the owners of Organization gamma\n") || !strings.Contains(c[2].Message, "Requested-Via: controller") {
		t.Fatalf("commits %+v; want the control plane, the adoption, then the grant of gamma's owner", c)
	}
	b, _, err = w.Read(context.Background(), gitwrite.FleetIntent("t1.omani.works"), intent.OfferRepo, grantPath)
	if err != nil {
		t.Fatal(err)
	}
	var file unstructured.Unstructured
	if err := yaml.Unmarshal(b, &file.Object); err != nil {
		t.Fatal(err)
	}
	role, _, _ := unstructured.NestedSlice(file.Object, "spec", "applications")
	if file.GetLabels()[intent.OwnerGrantLabel] != intent.OwnerGrantValue || file.GetLabels()[intent.ManagedByLabel] != intent.ManagedByValue ||
		len(role) != 1 || role[0].(map[string]interface{})["role"] != "admin" || len(file.GetOwnerReferences()) != 0 {
		t.Fatalf("the grant file: %v", file.Object)
	}
	if err := e.pass(context.Background()); err != nil || len(w.Commits()) != 3 {
		t.Fatalf("a second pass: %v, %d commits; want none new", err, len(w.Commits()))
	}
}

// controlPlaneEnv sets the environment handler.ControlPlaneIntent reads: the
// Sovereign t1.omani.works with the regions of SOVEREIGN_REGIONS_JSON and the
// provider pack provider (CLOUD_PROVIDER).
func controlPlaneEnv(t *testing.T, regions, provider string) {
	t.Helper()
	for k, v := range map[string]string{
		"SOVEREIGN_FQDN":               "t1.omani.works",
		"SOVEREIGN_REGIONS_JSON":       regions,
		"SOVEREIGN_PRIMARY_REGION":     "",
		"SOVEREIGN_REPLICA_REGION":     "",
		"SOVEREIGN_ENABLE_HOT_STANDBY": "",
		"OPERATOR_EMAIL":               "owner@example.org",
		"ORG_NAME":                     "",
		"CLOUD_PROVIDER":               provider,
	} {
		t.Setenv(k, v)
	}
}

// committedProviders is the provider of each region of the Environment file
// path that w holds.
func committedProviders(t *testing.T, w *fake.Writer, path string) []interface{} {
	t.Helper()
	b, _, err := w.Read(context.Background(), gitwrite.FleetIntent("t1.omani.works"), intent.OfferRepo, path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return regionProviders(t, b)
}

// regionProviders is the provider of each region of the Environment file b.
func regionProviders(t *testing.T, b []byte) []interface{} {
	t.Helper()
	var env map[string]interface{}
	if err := yaml.Unmarshal(b, &env); err != nil {
		t.Fatalf("the Environment file: %v\n%s", err, b)
	}
	regions, _, _ := unstructured.NestedSlice(env, "spec", "regions")
	out := []interface{}{}
	for _, r := range regions {
		m, _ := r.(map[string]interface{})
		out = append(out, m["provider"])
	}
	return out
}

// The control-plane Environment the start-up commits, as
// handler.ControlPlaneIntent computes it from this process's environment,
// carries the provider of each region's own record, else CLOUD_PROVIDER;
// neither is the provider of another cloud.
func TestEnvironmentIntentCommitsTheControlPlaneWithTheSovereignsProvider(t *testing.T) {
	for _, c := range []struct{ name, regions, want string }{
		{"from CLOUD_PROVIDER", `[{"cloudRegion":"fsn1"}]`, "hetzner"},
		{"from the region's record", `[{"provider":"oci","cloudRegion":"fra1"}]`, "oci"},
	} {
		t.Run(c.name, func(t *testing.T) {
			controlPlaneEnv(t, c.regions, "hetzner")
			e, w, _, _, _ := envFixture(t)
			e.controlPlane = handler.ControlPlaneIntent
			if err := e.pass(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := committedProviders(t, w, wireEnvDir+"/t1-omani-works-cp.yaml"); !reflect.DeepEqual(got, []interface{}{c.want}) {
				t.Fatalf("the committed control-plane Environment has the providers %v; want [%s]", got, c.want)
			}
		})
	}
}

// When a region has no provider, in its record or in CLOUD_PROVIDER, the
// start-up commits the control-plane Organization without its Environment and
// logs why once, though the start-up is tried again after Git refused it.
func TestEnvironmentIntentCommitsNoControlPlaneEnvironmentWithoutAProvider(t *testing.T) {
	controlPlaneEnv(t, `[{"cloudRegion":"fsn1"}]`, "")
	e, w, fail, _, _ := envFixture(t)
	var logs bytes.Buffer
	e.log = slog.New(slog.NewTextHandler(&logs, nil))
	e.controlPlane = handler.ControlPlaneIntent
	fail.Store(true)
	if err := e.pass(context.Background()); err == nil {
		t.Fatal("a pass while Git refuses the commit: no error")
	}
	fail.Store(false)
	if err := e.pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	c := w.Commits()
	if len(c) == 0 || !reflect.DeepEqual(c[0].Paths, []string{"clusters/t1.omani.works/intent/organizations/t1-omani-works.yaml"}) {
		t.Fatalf("commits %+v; want the control-plane Organization alone first", c)
	}
	for _, cm := range c {
		for _, p := range cm.Paths {
			if p == wireEnvDir+"/t1-omani-works-cp.yaml" {
				t.Fatalf("the control-plane Environment is committed with no provider: %+v", cm)
			}
		}
	}
	if n := strings.Count(logs.String(), "the control plane is not computed in full"); n != 1 || !strings.Contains(logs.String(), "CLOUD_PROVIDER is empty") {
		t.Fatalf("the reason is logged %d times; want once, naming CLOUD_PROVIDER:\n%s", n, logs.String())
	}
}

// giteaCommits is a Gitea that has no file, takes every commit of
// POST /repos/{owner}/{repo}/contents and records the files of each, and
// the token each file was committed with (its Authorization header).
type giteaCommits struct {
	mu    sync.Mutex
	files map[string][]byte
	auth  map[string]string
}

func (g *giteaCommits) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	rw.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/contents"):
		var req gitea.ChangeFilesRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(rw, err.Error(), http.StatusBadRequest)
			return
		}
		g.mu.Lock()
		for _, f := range req.Files {
			b, _ := base64.StdEncoding.DecodeString(f.ContentBase64)
			g.files[f.Path] = b
			if g.auth != nil {
				g.auth[f.Path] = r.Header.Get("Authorization")
			}
		}
		g.mu.Unlock()
		rw.WriteHeader(http.StatusCreated)
		_, _ = rw.Write([]byte(`{"commit":{"sha":"0123456789abcdef0123456789abcdef01234567"},"files":[]}`))
	case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/branches/"):
		_, _ = rw.Write([]byte(`{"commit":{"id":"0123456789abcdef0123456789abcdef01234567"}}`))
	default:
		rw.WriteHeader(http.StatusNotFound)
		_, _ = rw.Write([]byte(`{"message":"file not found"}`))
	}
}

func (g *giteaCommits) file(path string) []byte {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.files[path]
}

// TestSetK8sCacheStartsTheEnvironmentWriter: the start-up line of main that
// wires the cluster cache into the handler also starts the writer of the
// Environment files, built by its constructor over the intent dependencies of
// the Application routes: once the informers of Organizations and
// Environments of this Sovereign's cluster have synced, it commits the
// control-plane Environment to the fleet repository, with the provider of
// CLOUD_PROVIDER, as the fleet robot with that robot's token read from
// OpenBao (CTL-126).
func TestSetK8sCacheStartsTheEnvironmentWriter(t *testing.T) {
	g := &giteaCommits{files: map[string][]byte{}, auth: map[string]string{}}
	srv := httptest.NewServer(g)
	t.Cleanup(srv.Close)
	bao := httptest.NewServer(http.HandlerFunc(fleetRobotBao))
	t.Cleanup(bao.Close)
	saToken := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(saToken, []byte("sa-jwt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	prior := robotTokenFile
	robotTokenFile = saToken
	t.Cleanup(func() { robotTokenFile = prior })
	controlPlaneEnv(t, `[{"cloudRegion":"fsn1"}]`, "hetzner")
	for k, v := range map[string]string{
		"CATALYST_SELF_DEPLOYMENT_ID": "",
		"CATALYST_GITEA_URL":          srv.URL,
		"CATALYST_OPENBAO_ADDR":       bao.URL,
		"CATALYST_INTENT_SYNC_WAIT":   "",
		"CATALYST_DEPLOYMENTS_DIR":    t.TempDir(),
	} {
		t.Setenv(k, v)
	}
	// The writer also waits for the informer of UserAccess (the owner grants it
	// commits): without that kind it would never start.
	reg, listKinds := k8scache.NewRegistry(), map[schema.GroupVersionResource]string{}
	for _, k := range k8scache.DefaultKinds {
		switch k.Name {
		case "organization", "environment", "application":
			listKinds[k.GVR] = strings.ToUpper(k.Name[:1]) + k.Name[1:] + "List"
		case "useraccess":
			listKinds[k.GVR] = "UserAccessList"
		case "helmrelease":
			listKinds[k.GVR] = "HelmReleaseList"
		default:
			continue
		}
		if err := reg.Add(k); err != nil {
			t.Fatal(err)
		}
	}
	if len(listKinds) != 5 {
		t.Fatalf("the default kinds hold %d of organization, environment, application, useraccess and helmrelease; want 5", len(listKinds))
	}
	release := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "helm.toolkit.fluxcd.io/v2", "kind": "HelmRelease",
		"metadata": map[string]interface{}{"name": "bp-gitea", "namespace": "flux-system"},
	}}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	f, err := k8scache.NewFactory(k8scache.Config{Logger: log, Registry: reg, Clusters: []k8scache.ClusterRef{{
		ID:            "sovereign-t1.omani.works",
		DynamicClient: dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), listKinds, release),
		CoreClient:    kfake.NewSimpleClientset(),
	}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.Stop)
	if err := f.Start(context.Background()); err != nil {
		t.Fatal(err)
	}

	setK8sCache(testServer(t), log, &handler.Handler{}, nil, nil, f, k8scache.NewSARCache(), "")

	path := wireEnvDir + "/t1-omani-works-cp.yaml"
	deadline := time.Now().Add(10 * time.Second)
	for g.file(path) == nil {
		if time.Now().After(deadline) {
			t.Fatalf("after 10s no commit holds %s: the writer of the Environment files is not started", path)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got := regionProviders(t, g.file(path)); !reflect.DeepEqual(got, []interface{}{"hetzner"}) {
		t.Fatalf("the committed control-plane Environment has the providers %v; want [hetzner] (CLOUD_PROVIDER)", got)
	}
	g.mu.Lock()
	auth := g.auth[path]
	g.mu.Unlock()
	if auth != "token fleet-robot-token" {
		t.Fatalf("the control-plane Environment is committed with Authorization %q; want the fleet robot's token from OpenBao", auth)
	}

	// The same start registers the Applications of the spine (CTL-650).
	app := wireAppDir + "/platform-gitea.yaml"
	for deadline = time.Now().Add(10 * time.Second); g.file(app) == nil; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("after 10s no commit holds %s: the registration of the platform Applications is not started", app)
		}
	}
}

// fleetRobotBao is an OpenBao that gives the service account of catalyst-api
// (role workload, service-account token sa-jwt) the token of the fleet robot
// at the path intent.RobotTokenPath names, and nothing else.
func fleetRobotBao(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost && r.URL.Path == "/v1/auth/kubernetes/login" {
		var in struct{ Role, JWT string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		if in.Role != intent.RobotTokenRole || in.JWT != "sa-jwt" {
			http.Error(w, `{"errors":["permission denied"]}`, http.StatusForbidden)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"auth": map[string]any{"client_token": "s.read", "lease_duration": 900}})
		return
	}
	if r.Method != http.MethodGet || r.Header.Get("X-Vault-Token") != "s.read" ||
		r.URL.Path != "/v1/mounted/data/"+intent.RobotTokenPath(gitwrite.FleetIntent("t1.omani.works").Robot) {
		http.Error(w, `{"errors":["permission denied"]}`, http.StatusForbidden)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"data": map[string]string{"token": "fleet-robot-token"}}})
}
