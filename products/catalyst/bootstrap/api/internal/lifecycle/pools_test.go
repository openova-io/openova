package lifecycle

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/jointoken"
	// The packs register their node pool limits.
	_ "github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers/all"
)

// plRepoRoot is the repository root, read from this directory.
const plRepoRoot = "../../../../../../"

func plPath(region, name string) string {
	return "clusters/" + kkFQDN + "/regions/" + region + "/" + NodePoolsDir + "/" + name + ".yaml"
}

func plPool(name string, replicas int) []byte {
	return []byte("apiVersion: compose.openova.io/v1alpha1\nkind: NodePool\nmetadata:\n  name: " + name +
		"\n  namespace: catalyst-infra\nspec:\n  zone: \"\"\n  flavor: m7n.xlarge.8\n  replicas: " + strconv.Itoa(replicas) + "\n  labels: {}\n  taints: []\n")
}

// plWriter seeds the regions alpha (primary) and beta.
func plWriter(t *testing.T) *fake.Writer {
	return kkWriter(t)
}

type plCase struct {
	pack       string
	primary    string // "" when the API does not know the primary region
	git        bool
	joinTokens *jointoken.Record // the maker of the join token's record; nil: one that works
	noMaker    bool              // nothing makes the join token of pools with bounds
	nodes      []*corev1.Node    // of the cluster this API runs in
	noNodes    bool              // they cannot be read
	k3s        *OwnK3s           // nil: nothing is asked
}

var (
	plHuawei = plCase{pack: "huawei", primary: "alpha", git: true}
	plAws    = plCase{pack: "aws", primary: "alpha", git: true}
)

func plServe(t *testing.T, g gitwrite.Writer, c plCase, claims *auth.Claims, method, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	route := &PoolsRoute{FQDN: kkFQDN, Pack: c.pack, Primary: func() (string, bool) { return c.primary, c.primary != "" }}
	route.Clients = func() (kubernetes.Interface, error) {
		cs := k8sfake.NewSimpleClientset()
		if !c.noMaker {
			rec := c.joinTokens
			if rec == nil {
				rec = &jointoken.Record{SeenAt: metav1.Now()}
			}
			text, err := json.Marshal(rec)
			if err != nil {
				return nil, err
			}
			if err := cs.Tracker().Add(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: jointoken.Namespace, Name: jointoken.RecordConfigMap},
				Data: map[string]string{jointoken.RecordKey: string(text)}}); err != nil {
				return nil, err
			}
		}
		if c.noNodes {
			cs.PrependReactor("list", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, errors.New("no way to the cluster")
			})
		}
		for _, n := range c.nodes {
			if err := cs.Tracker().Add(n); err != nil {
				return nil, err
			}
		}
		return cs, nil
	}
	route.K3s = cmp.Or(c.k3s, okOrigin())
	if c.git {
		route.Git = g
	}
	router := chi.NewRouter()
	router.Get("/api/v1/sovereign/pools", route.List)
	router.Put("/api/v1/sovereign/pools/{region}/{name}", route.Put)
	router.Delete("/api/v1/sovereign/pools/{region}/{name}", route.Delete)
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	if claims != nil {
		req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, claims))
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

func plPut(t *testing.T, w *fake.Writer, region, name, body string) *httptest.ResponseRecorder {
	t.Helper()
	return plServe(t, w, plHuawei, kkOwner, http.MethodPut, "/api/v1/sovereign/pools/"+region+"/"+name, body)
}

func plRead(t *testing.T, w *fake.Writer, path string) map[string]interface{} {
	t.Helper()
	b, _, err := w.Read(context.Background(), gitwrite.Catalog(), FleetRepo, path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var doc map[string]interface{}
	if err := yaml.Unmarshal(b, &doc); err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	return doc
}

func plError(t *testing.T, rec *httptest.ResponseRecorder) (string, string) {
	t.Helper()
	var body struct{ Error, Field, Detail string }
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("body %s: %v", rec.Body, err)
	}
	return body.Error, body.Field
}

// The rendered pool is the template of each pack with its placeholders
// filled, plus the label and the annotation the template asks the writer to add.
func TestPoolRenderIsThePackTemplate(t *testing.T) {
	for _, pack := range []string{"aws", "huawei", "local"} {
		raw, err := os.ReadFile(filepath.Clean(plRepoRoot + "infra/providers/" + pack + "/workspaces/nodepool.yaml"))
		if err != nil {
			t.Fatalf("%s: %v", pack, err)
		}
		filled := strings.NewReplacer("__NAME__", "gpu", "__FLAVOR__", "small", "__REPLICAS__", "3", "__ZONE__", "az1").Replace(string(raw))
		var want map[string]interface{}
		if err := yaml.Unmarshal([]byte(filled), &want); err != nil {
			t.Fatalf("%s template: %v", pack, err)
		}
		meta := want["metadata"].(map[string]interface{})
		meta["labels"] = map[string]interface{}{"app.kubernetes.io/managed-by": "flux"}
		meta["annotations"] = map[string]interface{}{"catalyst.openova.io/change-id": "c1"}
		out, err := renderNodePool("gpu", "small", "az1", 3, nil, "c1")
		if err != nil {
			t.Fatal(err)
		}
		var got map[string]interface{}
		if err := yaml.Unmarshal(out, &got); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: rendered %v, the template gives %v", pack, got, want)
		}
	}
}

// Each cloud pack adds a pool with a flavor of its own cloud.
func TestPoolAddCommitsTheFile(t *testing.T) {
	for _, pc := range []struct {
		c      plCase
		flavor string
	}{
		{plHuawei, "m7n.xlarge.8"},
		{plAws, "m7i.xlarge"},
		{plAws, "m7i-flex.large"},
	} {
		t.Run(pc.c.pack+"/"+pc.flavor, func(t *testing.T) {
			plAddCommitsTheFile(t, pc.c, pc.flavor)
		})
	}
}

func plAddCommitsTheFile(t *testing.T, pc plCase, flavor string) {
	w := plWriter(t)
	rec := plServe(t, w, pc, kkOwner, http.MethodPut, "/api/v1/sovereign/pools/alpha/gpu", `{"replicas":2,"flavor":"`+flavor+`"}`)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status %d, body %s", rec.Code, rec.Body)
	}
	commits := w.Commits()
	if len(commits) != 1 {
		t.Fatalf("%d commits, want 1", len(commits))
	}
	c := commits[0]
	if want := []string{plPath("alpha", "gpu")}; !reflect.DeepEqual(c.Paths, want) {
		t.Fatalf("paths %v, want %v", c.Paths, want)
	}
	if !strings.HasPrefix(c.Message, "pools: add alpha/gpu with 2\n") || !strings.HasSuffix(strings.TrimSpace(c.Message), "Requested-Via: api") {
		t.Fatalf("message %q", c.Message)
	}
	if c.Author.Email != kkOwner.Email {
		t.Fatalf("author %v, want %s", c.Author, kkOwner.Email)
	}
	var body struct {
		Commit string
		Paths  []string
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.Commit != c.SHA || len(body.Paths) != 1 || body.Paths[0] != plPath("alpha", "gpu") {
		t.Fatalf("body %s (%v), commit %s", rec.Body, err, c.SHA)
	}
	doc := plRead(t, w, plPath("alpha", "gpu"))
	meta := doc["metadata"].(map[string]interface{})
	spec := doc["spec"].(map[string]interface{})
	if meta["name"] != "gpu" || meta["namespace"] != "catalyst-infra" || spec["flavor"] != flavor || spec["zone"] != "" || spec["replicas"] != float64(2) {
		t.Fatalf("document %v", doc)
	}
	if meta["labels"].(map[string]interface{})["app.kubernetes.io/managed-by"] != "flux" {
		t.Fatalf("labels %v", meta["labels"])
	}
	id := meta["annotations"].(map[string]interface{})["catalyst.openova.io/change-id"]
	if id == "" || !strings.Contains(c.Message, "\nChange-Id: "+id.(string)+"\n") {
		t.Fatalf("change-id %v, message %q", id, c.Message)
	}
}

func TestPoolCountIsTheOnlyChange(t *testing.T) {
	w := plWriter(t)
	w.Put(FleetRepo, plPath("alpha", "gpu"), plPool("gpu", 2))
	rec := plPut(t, w, "alpha", "gpu", `{"replicas":5}`)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status %d, body %s", rec.Code, rec.Body)
	}
	doc := plRead(t, w, plPath("alpha", "gpu"))
	spec := doc["spec"].(map[string]interface{})
	if spec["replicas"] != float64(5) || spec["flavor"] != "m7n.xlarge.8" {
		t.Fatalf("spec %v", spec)
	}
	meta := doc["metadata"].(map[string]interface{})
	id, _ := meta["annotations"].(map[string]interface{})["catalyst.openova.io/change-id"].(string)
	if meta["labels"].(map[string]interface{})["app.kubernetes.io/managed-by"] != "flux" || id == "" {
		t.Fatalf("metadata %v", meta)
	}
	if c := w.Commits(); len(c) != 1 || !strings.HasPrefix(c[0].Message, "pools: set alpha/gpu to 5\n") || !strings.Contains(c[0].Message, "\nChange-Id: "+id+"\n") {
		t.Fatalf("commits %v", c)
	}
	// The same count, with the same flavor and zone, makes no commit.
	if rec := plPut(t, w, "alpha", "gpu", `{"replicas":5,"flavor":"m7n.xlarge.8","zone":""}`); rec.Code != http.StatusAccepted {
		t.Fatalf("same count: status %d, body %s", rec.Code, rec.Body)
	}
	if n := len(w.Commits()); n != 1 {
		t.Fatalf("the same count made %d commits, want 1", n)
	}
	for _, c := range []struct{ body, field string }{
		{`{"replicas":5,"flavor":"m7n.2xlarge.8"}`, "flavor"},
		{`{"replicas":5,"zone":"az2"}`, "zone"},
	} {
		rec := plPut(t, w, "alpha", "gpu", c.body)
		if code, field := plError(t, rec); rec.Code != http.StatusConflict || code != "fixed-at-creation" || field != c.field {
			t.Fatalf("%s: status %d, body %s", c.body, rec.Code, rec.Body)
		}
	}
	if n := len(w.Commits()); n != 1 {
		t.Fatalf("a refused change made %d commits, want 1", n)
	}
}

func TestPoolRefusals(t *testing.T) {
	admin := &auth.Claims{Email: "admin@example.test", Tier: "admin"}
	local := plCase{pack: "local", primary: "alpha", git: true}
	cases := []struct {
		name   string
		c      plCase
		claims *auth.Claims
		target string
		body   string
		status int
		code   string
		field  string
	}{
		{"no session", plHuawei, nil, "alpha/gpu", `{"replicas":1,"flavor":"m7n.xlarge.8"}`, 403, "forbidden", ""},
		{"not owner", plHuawei, admin, "alpha/gpu", `{"replicas":1,"flavor":"m7n.xlarge.8"}`, 403, "forbidden", ""},
		{"name starts with a digit", plHuawei, kkOwner, "alpha/1gpu", `{"replicas":1,"flavor":"m7n.xlarge.8"}`, 400, "bad-name", "name"},
		{"name upper case", plHuawei, kkOwner, "alpha/Gpu", `{"replicas":1,"flavor":"m7n.xlarge.8"}`, 400, "bad-name", "name"},
		{"name of 21 characters", plHuawei, kkOwner, "alpha/" + strings.Repeat("a", 21), `{"replicas":1,"flavor":"m7n.xlarge.8"}`, 400, "bad-name", "name"},
		{"name ends with a dash", plHuawei, kkOwner, "alpha/gpu-", `{"replicas":1,"flavor":"m7n.xlarge.8"}`, 400, "bad-name", "name"},
		{"base Workspace", plHuawei, kkOwner, "alpha/sovereign-base", `{"replicas":1,"flavor":"m7n.xlarge.8"}`, 400, "reserved-name", "name"},
		{"state canary", plHuawei, kkOwner, "alpha/state-canary", `{"replicas":1,"flavor":"m7n.xlarge.8"}`, 400, "reserved-name", "name"},
		{"unknown field", plHuawei, kkOwner, "alpha/gpu", `{"count":1}`, 400, "bad-body", ""},
		{"no count", plHuawei, kkOwner, "alpha/gpu", `{"flavor":"m7n.xlarge.8"}`, 400, "bad-replicas", "replicas"},
		{"negative count", plHuawei, kkOwner, "alpha/gpu", `{"replicas":-1,"flavor":"m7n.xlarge.8"}`, 400, "bad-replicas", "replicas"},
		{"count over the huawei limit", plHuawei, kkOwner, "alpha/gpu", `{"replicas":101,"flavor":"m7n.xlarge.8"}`, 400, "bad-replicas", "replicas"},
		{"count over the local limit", local, kkOwner, "alpha/gpu", `{"replicas":17,"flavor":"small"}`, 400, "bad-replicas", "replicas"},
		{"huawei flavor without a dot", plHuawei, kkOwner, "alpha/gpu", `{"replicas":1,"flavor":"m7n"}`, 400, "bad-flavor", "flavor"},
		{"aws flavor of the second cloud", plAws, kkOwner, "alpha/gpu", `{"replicas":1,"flavor":"m7n.xlarge.8"}`, 400, "bad-flavor", "flavor"},
		{"count over the aws limit", plAws, kkOwner, "alpha/gpu", `{"replicas":101,"flavor":"m7i.xlarge"}`, 400, "bad-replicas", "replicas"},
		{"local flavor not listed", local, kkOwner, "alpha/gpu", `{"replicas":1,"flavor":"large"}`, 400, "bad-flavor", "flavor"},
		{"new pool without a flavor", plHuawei, kkOwner, "alpha/gpu", `{"replicas":1}`, 400, "bad-flavor", "flavor"},
		{"bad zone", plHuawei, kkOwner, "alpha/gpu", `{"replicas":1,"flavor":"m7n.xlarge.8","zone":"-az"}`, 400, "bad-zone", "zone"},
		{"pack without a template", plCase{pack: "hetzner", primary: "alpha", git: true}, kkOwner, "alpha/gpu", `{"replicas":1,"flavor":"cx22"}`, 409, "no-pool-template", ""},
		{"no pack", plCase{primary: "alpha", git: true}, kkOwner, "alpha/gpu", `{"replicas":1,"flavor":"m7n.xlarge.8"}`, 409, "no-pool-template", ""},
		{"no commit library", plCase{pack: "huawei", primary: "alpha"}, kkOwner, "alpha/gpu", `{"replicas":1,"flavor":"m7n.xlarge.8"}`, 503, "git-not-configured", ""},
		{"unknown region", plHuawei, kkOwner, "gamma/gpu", `{"replicas":1,"flavor":"m7n.xlarge.8"}`, 400, "unknown-region", "region"},
		{"secondary region", plHuawei, kkOwner, "beta/gpu", `{"replicas":1,"flavor":"m7n.xlarge.8"}`, 400, "secondary-region", "region"},
		{"primary unknown", plCase{pack: "huawei", git: true}, kkOwner, "alpha/gpu", `{"replicas":1,"flavor":"m7n.xlarge.8"}`, 409, "primary-unknown", ""},
		{"name of a virtual machine", plHuawei, kkOwner, "alpha/vm1", `{"replicas":1,"flavor":"m7n.xlarge.8"}`, 409, "name-taken", "name"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := plWriter(t)
			w.Put(FleetRepo, "clusters/"+kkFQDN+"/regions/alpha/"+InfrastructureDir+"/virtualmachines/vm1.yaml", []byte("kind: VirtualMachine\n"))
			rec := plServe(t, w, tc.c, tc.claims, http.MethodPut, "/api/v1/sovereign/pools/"+tc.target, tc.body)
			if code, field := plError(t, rec); rec.Code != tc.status || code != tc.code || field != tc.field {
				t.Fatalf("status %d, body %s; want %d %s field %q", rec.Code, rec.Body, tc.status, tc.code, tc.field)
			}
			if n := len(w.Commits()); n != 0 {
				t.Fatalf("a refused request made %d commits", n)
			}
		})
	}
}

// The limits of the local pack: its two flavors and 16 machines are accepted.
func TestPoolLocalPackLimitsAccepted(t *testing.T) {
	w := plWriter(t)
	rec := plServe(t, w, plCase{pack: "local", primary: "alpha", git: true}, kkOwner, http.MethodPut, "/api/v1/sovereign/pools/alpha/edge", `{"replicas":16,"flavor":"medium","zone":"alpha"}`)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status %d, body %s", rec.Code, rec.Body)
	}
}

// The count limit of a pack is a count it accepts: 100 machines on the pack
// whose module allows 100.
func TestPoolCountAtThePackLimitAccepted(t *testing.T) {
	w := plWriter(t)
	if rec := plPut(t, w, "alpha", "gpu", `{"replicas":100,"flavor":"m7n.xlarge.8"}`); rec.Code != http.StatusAccepted {
		t.Fatalf("status %d, body %s", rec.Code, rec.Body)
	}
}

func TestPoolRemove(t *testing.T) {
	w := plWriter(t)
	w.Put(FleetRepo, plPath("alpha", "gpu"), plPool("gpu", 2))
	w.Put(FleetRepo, plPath("beta", "stray"), plPool("stray", 3))
	del := func(c plCase, claims *auth.Claims, target string) *httptest.ResponseRecorder {
		return plServe(t, w, c, claims, http.MethodDelete, "/api/v1/sovereign/pools/"+target, "")
	}
	for _, tc := range []struct {
		name   string
		c      plCase
		claims *auth.Claims
		target string
		status int
		code   string
	}{
		{"not owner", plHuawei, &auth.Claims{Tier: "admin"}, "alpha/gpu", 403, "forbidden"},
		{"reserved name", plHuawei, kkOwner, "alpha/state-canary", 400, "reserved-name"},
		{"no commit library", plCase{pack: "huawei", primary: "alpha"}, kkOwner, "alpha/gpu", 503, "git-not-configured"},
		{"unknown region", plHuawei, kkOwner, "gamma/gpu", 400, "unknown-region"},
		{"no pool", plHuawei, kkOwner, "alpha/cpu", 404, "no-pool"},
		{"nodes left", plHuawei, kkOwner, "alpha/gpu", 409, "pool-not-empty"},
		{"nodes left, primary unknown", plCase{pack: "huawei", git: true}, kkOwner, "beta/stray", 409, "pool-not-empty"},
	} {
		rec := del(tc.c, tc.claims, tc.target)
		if code, _ := plError(t, rec); rec.Code != tc.status || code != tc.code {
			t.Fatalf("%s: status %d, body %s; want %d %s", tc.name, rec.Code, rec.Body, tc.status, tc.code)
		}
	}
	if n := len(w.Commits()); n != 0 {
		t.Fatalf("a refused removal made %d commits", n)
	}
	// A pool of a secondary region never composed: it is removed as it is.
	if rec := del(plHuawei, kkOwner, "beta/stray"); rec.Code != http.StatusAccepted {
		t.Fatalf("secondary: status %d, body %s", rec.Code, rec.Body)
	}
	// At count 0 the pool of the primary region is removed.
	if rec := plPut(t, w, "alpha", "gpu", `{"replicas":0}`); rec.Code != http.StatusAccepted {
		t.Fatalf("scale to 0: status %d, body %s", rec.Code, rec.Body)
	}
	if rec := del(plHuawei, kkOwner, "alpha/gpu"); rec.Code != http.StatusAccepted {
		t.Fatalf("remove: status %d, body %s", rec.Code, rec.Body)
	}
	commits := w.Commits()
	if len(commits) != 3 || !strings.HasPrefix(commits[2].Message, "pools: remove alpha/gpu\n") || !reflect.DeepEqual(commits[2].Paths, []string{plPath("alpha", "gpu")}) {
		t.Fatalf("commits %v", commits)
	}
	for _, p := range []string{plPath("alpha", "gpu"), plPath("beta", "stray")} {
		if _, _, err := w.Read(context.Background(), gitwrite.Catalog(), FleetRepo, p); !errors.Is(err, gitwrite.ErrNotFound) {
			t.Fatalf("%s after removal: %v", p, err)
		}
	}
}

func TestPoolList(t *testing.T) {
	w := plWriter(t)
	w.Put(FleetRepo, plPath("alpha", "gpu"), plPool("gpu", 2))
	w.Put(FleetRepo, plPath("alpha", "broken"), []byte("kind: ConfigMap\n"))
	w.Put(FleetRepo, "clusters/"+kkFQDN+"/regions/alpha/"+NodePoolsDir+"/README.md", []byte("not a pool\n"))
	rec := plServe(t, w, plCase{pack: "local", primary: "alpha", git: true}, kkOwner, http.MethodGet, "/api/v1/sovereign/pools", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d, body %s", rec.Code, rec.Body)
	}
	var body struct {
		Pack, Primary, FlavorRule string
		MaxReplicas               int
		Flavors, Regions          []string
		Pools                     []Pool
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Pack != "local" || body.Primary != "alpha" || body.MaxReplicas != 16 || !reflect.DeepEqual(body.Flavors, []string{"small", "medium"}) || !reflect.DeepEqual(body.Regions, []string{"alpha", "beta"}) || body.FlavorRule == "" {
		t.Fatalf("body %s", rec.Body)
	}
	want := []Pool{
		{Region: "alpha", Name: "broken", Path: plPath("alpha", "broken"), Error: "not the NodePool broken of compose.openova.io/v1alpha1"},
		{Region: "alpha", Name: "gpu", Path: plPath("alpha", "gpu"), Flavor: "m7n.xlarge.8", Replicas: 2},
	}
	if !reflect.DeepEqual(body.Pools, want) {
		t.Fatalf("pools %+v, want %+v", body.Pools, want)
	}
	if rec := plServe(t, w, plHuawei, nil, http.MethodGet, "/api/v1/sovereign/pools", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("no session: status %d", rec.Code)
	}
	if rec := plServe(t, w, plCase{pack: "huawei", primary: "alpha"}, kkOwner, http.MethodGet, "/api/v1/sovereign/pools", ""); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("no commit library: status %d", rec.Code)
	}
}

// plRacer commits next to path right before the route's commit lands, as
// another writer between the route's read and its commit.
type plRacer struct {
	*fake.Writer
	path string
	next []byte
}

func (r plRacer) Commit(ctx context.Context, c gitwrite.Change) (gitwrite.Result, error) {
	r.Put(FleetRepo, r.path, r.next)
	return r.Writer.Commit(ctx, c)
}

func TestPoolWritesRefuseAFileChangedSinceTheRead(t *testing.T) {
	for _, c := range []struct {
		name, method, body string
		before             []byte // nil: the pool is absent at the route's read
	}{
		{"count", http.MethodPut, `{"replicas":5}`, plPool("gpu", 0)},
		{"remove", http.MethodDelete, "", plPool("gpu", 0)},
		// The route reads no file, another writer adds the same pool, then
		// the route commits its own add.
		{"add", http.MethodPut, `{"replicas":5,"flavor":"m7n.xlarge.8"}`, nil},
	} {
		w := plWriter(t)
		if c.before != nil {
			w.Put(FleetRepo, plPath("alpha", "gpu"), c.before)
		}
		other := plPool("gpu", 1)
		racer := plRacer{Writer: w, path: plPath("alpha", "gpu"), next: other}
		rec := plServe(t, racer, plHuawei, kkOwner, c.method, "/api/v1/sovereign/pools/alpha/gpu", c.body)
		if code, _ := plError(t, rec); rec.Code != http.StatusConflict || code != "head-moved" {
			t.Fatalf("%s: status %d, body %s", c.name, rec.Code, rec.Body)
		}
		if n := len(w.Commits()); n != 0 {
			t.Fatalf("%s: %d commits over the other writer's change", c.name, n)
		}
		if got, _, err := w.Read(context.Background(), gitwrite.Catalog(), FleetRepo, plPath("alpha", "gpu")); err != nil || !bytes.Equal(got, other) {
			t.Fatalf("%s: the other writer's pool is now %q (%v), want %q", c.name, got, err, other)
		}
	}
}

// Without the name of this Sovereign (SOVEREIGN_FQDN) the routes cannot find
// its folder of the fleet repository: each answers 503, never 500.
func TestPoolRoutesWithoutTheSovereignName(t *testing.T) {
	w := plWriter(t)
	route := &PoolsRoute{Git: w, Pack: "huawei", Primary: func() (string, bool) { return "alpha", true }}
	router := chi.NewRouter()
	router.Get("/api/v1/sovereign/pools", route.List)
	router.Put("/api/v1/sovereign/pools/{region}/{name}", route.Put)
	router.Delete("/api/v1/sovereign/pools/{region}/{name}", route.Delete)
	for _, c := range []struct{ method, target, body string }{
		{http.MethodGet, "/api/v1/sovereign/pools", ""},
		{http.MethodPut, "/api/v1/sovereign/pools/alpha/gpu", `{"replicas":1,"flavor":"m7n.xlarge.8"}`},
		{http.MethodDelete, "/api/v1/sovereign/pools/alpha/gpu", ""},
	} {
		req := httptest.NewRequest(c.method, c.target, strings.NewReader(c.body))
		req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, kkOwner))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if code, _ := plError(t, rec); rec.Code != http.StatusServiceUnavailable || code != "git-not-configured" {
			t.Fatalf("%s: status %d, body %s", c.method, rec.Code, rec.Body)
		}
	}
	if n := len(w.Commits()); n != 0 {
		t.Fatalf("%d commits without the Sovereign's name", n)
	}
}

func TestReadNodePoolRefusesAFractionalCount(t *testing.T) {
	if _, err := readNodePool(plPool("other", 1), "gpu"); err == nil {
		t.Fatal("the pool other was read as gpu")
	}
	if _, err := readNodePool([]byte("apiVersion: compose.openova.io/v1alpha1\nkind: NodePool\nmetadata:\n  name: gpu\nspec:\n  replicas: 1.5\n"), "gpu"); err == nil {
		t.Fatal("a count of 1.5 was read")
	}
	if _, err := readNodePool([]byte("apiVersion: compose.openova.io/v1alpha1\nkind: NodePool\nmetadata:\n  name: gpu\nspec:\n  replicas: -1\n"), "gpu"); err == nil {
		t.Fatal("a count of -1 was read")
	}
}

func TestPoolsRoutePrimary(t *testing.T) {
	for _, c := range []struct {
		name   string
		source func() (string, bool)
		want   bool
	}{
		{"no source", nil, false},
		{"empty id", func() (string, bool) { return "", true }, false},
		{"known", func() (string, bool) { return "alpha", true }, true},
	} {
		if id, ok := (&PoolsRoute{Primary: c.source}).primary(); ok != c.want {
			t.Errorf("%s: primary %q %v, want %v", c.name, id, ok, c.want)
		}
	}
}
