package gatewayfirewall

// The fixture of the tests: an in-memory cache of the primary region, the
// in-memory Gitea of package gitwrite/fake behind a writer that plays Flux
// (it applies each commit to the cache after a delay, or never while off is
// set, the live read that lags), and the real routes on a chi router. No
// cluster client exists anywhere in it.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

const (
	testCluster = "c1"
	testFQDN    = "example.invalid"
	gwNS        = "gateway-system"
	gwName      = "public"
)

type fakeCache struct {
	mu       sync.Mutex
	objects  map[string]*unstructured.Unstructured
	watchers map[string][]chan intent.CacheEvent
	unserved map[string]bool
}

func newFakeCache() *fakeCache {
	return &fakeCache{objects: map[string]*unstructured.Unstructured{}, watchers: map[string][]chan intent.CacheEvent{}, unserved: map[string]bool{}}
}

func key(kind, ns, name string) string { return kind + "|" + ns + "|" + name }

func (c *fakeCache) Get(clusterID, kind, ns, name string) *unstructured.Unstructured {
	c.mu.Lock()
	defer c.mu.Unlock()
	if clusterID != testCluster {
		return nil
	}
	if o, ok := c.objects[key(kind, ns, name)]; ok {
		return o.DeepCopy()
	}
	return nil
}

func (c *fakeCache) Watch(_, kind string) (<-chan intent.CacheEvent, func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	ch := make(chan intent.CacheEvent, 64)
	c.watchers[kind] = append(c.watchers[kind], ch)
	return ch, func() {} // event drops what a full channel cannot take
}

func (c *fakeCache) event(kind, typ string, o *unstructured.Unstructured) {
	for _, ch := range c.watchers[kind] {
		select {
		case ch <- intent.CacheEvent{Type: typ, Object: o.DeepCopy()}:
		default:
		}
	}
}

func (c *fakeCache) set(o *unstructured.Unstructured) {
	c.mu.Lock()
	defer c.mu.Unlock()
	kind := strings.ToLower(o.GetKind())
	c.objects[key(kind, o.GetNamespace(), o.GetName())] = o.DeepCopy()
	c.event(kind, "MODIFIED", o)
}

func (c *fakeCache) remove(kind, ns, name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if o, ok := c.objects[key(kind, ns, name)]; ok {
		delete(c.objects, key(kind, ns, name))
		c.event(kind, "DELETED", o)
	}
}

func (c *fakeCache) list(_, kind string) ([]*unstructured.Unstructured, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.unserved[kind] {
		return nil, errKindNotServed
	}
	var out []*unstructured.Unstructured
	for k, o := range c.objects {
		if strings.HasPrefix(k, kind+"|") {
			out = append(out, o.DeepCopy())
		}
	}
	return out, nil
}

var errKindNotServed = errors.New("kind not registered")

// flux is the commit library of the tests, playing Flux after each commit.
type flux struct {
	*fake.Writer
	cache *fakeCache
	mu    sync.Mutex
	off   atomic.Bool // Flux applies nothing: the live read lags
	paths map[string][3]string
	wg    sync.WaitGroup
}

func (f *flux) Commit(ctx context.Context, c gitwrite.Change) (gitwrite.Result, error) {
	res, err := f.Writer.Commit(ctx, c)
	if err != nil || !res.Committed || f.off.Load() {
		return res, err
	}
	f.wg.Add(1)
	go func() {
		defer f.wg.Done()
		time.Sleep(10 * time.Millisecond)
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, fc := range c.Files {
			if fc.Op == gitwrite.OpDelete {
				if k, ok := f.paths[fc.Path]; ok {
					f.cache.remove(k[0], k[1], k[2])
				}
				continue
			}
			m := map[string]interface{}{}
			if yaml.Unmarshal(fc.Content, &m) != nil {
				continue
			}
			o := &unstructured.Unstructured{Object: m}
			o.SetGeneration(1)
			f.paths[fc.Path] = [3]string{strings.ToLower(o.GetKind()), o.GetNamespace(), o.GetName()}
			f.cache.set(o)
		}
	}()
	return res, nil
}

// commits is the number of commits the in-memory Gitea holds.
func (f *flux) commits() int { return len(f.Commits()) }

type env struct {
	t     *testing.T
	git   *flux
	cache *fakeCache
	d     intent.Deps
	dErr  error
	sync  map[string]bool
	h     http.Handler
}

func newEnv(t *testing.T) *env {
	t.Helper()
	w := fake.New()
	t.Cleanup(w.Close)
	c := newFakeCache()
	f := &flux{Writer: w, cache: c, paths: map[string][3]string{}}
	t.Cleanup(f.wg.Wait)
	e := &env{t: t, git: f, cache: c, sync: map[string]bool{},
		d: intent.Deps{Git: f, Cache: c, ClusterID: testCluster, FQDN: testFQDN, SyncWait: 2 * time.Second}}
	rt := &Routes{
		Deps:   func() (intent.Deps, error) { return e.d, e.dErr },
		List:   c.list,
		Synced: func(_, kind string) bool { return !e.sync[kind] },
	}
	r := chi.NewRouter()
	rt.Register(r)
	e.h = r
	e.gateway(gwNS, gwName)
	for _, in := range nativeInputs {
		e.input(in.kind, gwNS, in.name)
	}
	return e
}

// input puts one variable file of waf-native in the primary region.
func (e *env) input(kind, ns, name string) {
	o := &unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": "v1", "kind": map[string]string{"configmap": "ConfigMap", "secret": "Secret"}[kind]}}
	o.SetNamespace(ns)
	o.SetName(name)
	e.cache.set(o)
}

// gateway puts a Gateway in the primary region whose listeners are off the
// public host ports, the state both implementations can run in.
func (e *env) gateway(ns, name string) { e.gatewayOn(ns, name, 10443, 10080) }

// gatewayOn puts a Gateway in the primary region that listens on ports.
func (e *env) gatewayOn(ns, name string, ports ...int64) {
	listeners := make([]interface{}, 0, len(ports))
	for _, p := range ports {
		listeners = append(listeners, map[string]interface{}{"name": fmt.Sprintf("l%d", p), "port": p})
	}
	o := &unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": "gateway.networking.k8s.io/v1", "kind": "Gateway",
		"spec": map[string]interface{}{"listeners": listeners}}}
	o.SetNamespace(ns)
	o.SetName(name)
	e.cache.set(o)
}

// handWAF puts a WebApplicationFirewall of a Gateway in the primary region
// that no file of the fleet repository holds.
func (e *env) handWAF(ns, name, gateway string) {
	o := &unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": intent.FirewallAPIVersion, "kind": intent.FirewallKind,
		"spec": map[string]interface{}{"gatewayRef": map[string]interface{}{"name": gateway}, "mode": "detect", "level": int64(1)}}}
	o.SetNamespace(ns)
	o.SetName(name)
	e.cache.set(o)
}

// do calls a route of the Gateway ns/name as who, with the header pairs hdr,
// and returns the status, the header and the decoded body.
func (e *env) do(who *auth.Claims, method, ns, name string, body any, hdr ...string) (int, http.Header, map[string]any) {
	e.t.Helper()
	var raw []byte
	switch b := body.(type) {
	case nil:
	case string:
		raw = []byte(b)
	default:
		raw, _ = json.Marshal(b)
	}
	req := httptest.NewRequest(method, "/api/v1/sovereigns/s1/gateways/"+ns+"/"+name+"/firewall", bytes.NewReader(raw))
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	if who != nil {
		req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, who))
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, rec.Header(), out
}

// committed is the choice of the committed file of the Gateway and its blob;
// a zero choice and "" when there is no file.
func (e *env) committed(ns, gw string) (intent.FirewallChoice, string) {
	e.t.Helper()
	obj, sha, err := intent.CommittedFirewall(context.Background(), e.d, ns, gw)
	if errors.Is(err, gitwrite.ErrNotFound) {
		return intent.FirewallChoice{}, ""
	}
	if err != nil {
		e.t.Fatal(err)
	}
	return intent.FirewallChoiceOf(obj), sha
}

func choice(impl, mode string, level int) map[string]any {
	return map[string]any{"implementation": impl, "mode": mode, "level": level}
}

func sessionOf(email, tier string) *auth.Claims { return &auth.Claims{Email: email, Tier: tier} }

var (
	owner     = sessionOf("owner@example.org", "owner")
	admin     = sessionOf("admin@example.org", "admin")
	operator  = sessionOf("op@example.org", "operator")
	dev       = sessionOf("dev@example.org", "developer")
	realmOp   = &auth.Claims{Email: "realm@example.org", RealmAccess: auth.RealmAccess{Roles: []string{"catalyst-operator"}}}
	realmAdm  = &auth.Claims{Email: "realmadm@example.org", RealmAccess: auth.RealmAccess{Roles: []string{"catalyst-admin"}}}
	realmOwn  = &auth.Claims{Email: "realmown@example.org", RealmAccess: auth.RealmAccess{Roles: []string{"catalyst-owner"}}}
	orgDev    = &auth.Claims{Email: "orgdev@example.org", Tier: "developer", Org: "acme"}
	orgOwner  = &auth.Claims{Email: "orgowner@example.org", Tier: "owner", Org: "acme"}
	orgAdmin  = &auth.Claims{Email: "orgadmin@example.org", Tier: auth.OrgScopedTier, Org: "acme"}
	orgNoOrg  = &auth.Claims{Email: "orgadmin2@example.org", Tier: auth.OrgScopedTier}
	agent     = &auth.Claims{Email: "bot@example.org", Tier: "admin", Typ: "agent"}
	noAddress = &auth.Claims{Tier: "owner"}
)
