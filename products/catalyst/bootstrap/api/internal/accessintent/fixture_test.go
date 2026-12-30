package accessintent

// The fixture of the tests: an in-memory cache of the primary region, the
// in-memory Gitea of package gitwrite/fake behind a writer that plays Flux
// (it applies each commit to the cache after a delay, bumping generation
// when the spec changes and keeping the controller's status), and the real
// routes on a chi router. No cluster client exists anywhere in it.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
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
)

var testNow = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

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

func (c *fakeCache) Watch(clusterID, kind string) (<-chan intent.CacheEvent, func()) {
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

// apply is Flux applying a file: a changed spec bumps generation, and the
// controller's status stays until the controller writes it again.
func (c *fakeCache) apply(o *unstructured.Unstructured) {
	c.mu.Lock()
	old, ok := c.objects[key(strings.ToLower(o.GetKind()), o.GetNamespace(), o.GetName())]
	c.mu.Unlock()
	o.SetGeneration(1)
	if ok {
		o.SetGeneration(old.GetGeneration())
		if !reflect.DeepEqual(old.Object["spec"], o.Object["spec"]) {
			o.SetGeneration(old.GetGeneration() + 1)
		}
		if st, ok := old.Object["status"]; ok {
			o.Object["status"] = st
		}
	}
	c.set(o)
}

func (c *fakeCache) list(clusterID, kind string) ([]*unstructured.Unstructured, error) {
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

// status is the access controller writing the phase of a grant for the
// generation it holds now.
func (c *fakeCache) status(ns, name, phase, reason string) {
	o := c.Get(testCluster, "accessgrant", ns, name)
	o.Object["status"] = map[string]interface{}{"phase": phase, "reason": reason, "observedGeneration": o.GetGeneration()}
	c.set(o)
}

// flux is the commit library of the tests, playing Flux after each commit.
// before (set between calls) runs once, just before the next commit: another writer.
type flux struct {
	*fake.Writer
	cache  *fakeCache
	delay  time.Duration
	mu     sync.Mutex
	off    atomic.Bool // Flux applies nothing
	before func()
	paths  map[string][3]string
	wg     sync.WaitGroup
}

func (f *flux) Commit(ctx context.Context, c gitwrite.Change) (gitwrite.Result, error) {
	f.mu.Lock()
	hook := f.before
	f.before = nil
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	res, err := f.Writer.Commit(ctx, c)
	if err != nil || !res.Committed || f.off.Load() {
		return res, err
	}
	f.wg.Add(1)
	go func() {
		defer f.wg.Done()
		time.Sleep(f.delay)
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
			f.paths[fc.Path] = [3]string{strings.ToLower(o.GetKind()), o.GetNamespace(), o.GetName()}
			f.cache.apply(o)
		}
	}()
	return res, nil
}

type env struct {
	t     *testing.T
	git   *flux
	cache *fakeCache
	d     intent.Deps
	dErr  error
	sync  bool
	now   time.Time
	h     http.Handler
}

func newEnv(t *testing.T) *env {
	t.Helper()
	w := fake.New()
	t.Cleanup(w.Close)
	c := newFakeCache()
	f := &flux{Writer: w, cache: c, delay: 10 * time.Millisecond, paths: map[string][3]string{}}
	t.Cleanup(f.wg.Wait)
	e := &env{t: t, git: f, cache: c, sync: true, now: testNow,
		d: intent.Deps{Git: f, Cache: c, ClusterID: testCluster, FQDN: testFQDN, SyncWait: 3 * time.Second}}
	rt := &Routes{
		Deps:   func() (intent.Deps, error) { return e.d, e.dErr },
		List:   c.list,
		Synced: func(string, string) bool { return e.sync },
		Now:    func() time.Time { return e.now },
	}
	r := chi.NewRouter()
	rt.Register(r)
	e.h = r
	e.namespace("shop", "acme")
	e.namespace("north", "other")
	e.target("shop", "db", map[string]interface{}{"kind": "pod", "pod": map[string]interface{}{"selector": map[string]interface{}{"app": "db"}},
		"policy": map[string]interface{}{"approval": map[string]interface{}{"required": true, "count": int64(1), "approvers": map[string]interface{}{"minTier": "admin"}},
			"requesters": map[string]interface{}{"minTier": "developer"}, "maxDuration": "2h"}})
	e.target("shop", "strict", map[string]interface{}{"kind": "pod", "pod": map[string]interface{}{"selector": map[string]interface{}{"app": "pay"}},
		"policy": map[string]interface{}{"approval": map[string]interface{}{"required": true, "count": int64(2), "approvers": map[string]interface{}{"minTier": "owner"}},
			"requesters": map[string]interface{}{"minTier": "operator"}, "maxDuration": "1h"}})
	e.target("shop", "open", map[string]interface{}{"kind": "pod", "pod": map[string]interface{}{"selector": map[string]interface{}{"app": "web"}},
		"policy": map[string]interface{}{"approval": map[string]interface{}{"required": false, "count": int64(1), "approvers": map[string]interface{}{"minTier": "admin"}},
			"requesters": map[string]interface{}{"minTier": "developer"}, "maxDuration": "1h"}})
	e.target("north", "vault", map[string]interface{}{"kind": "pod", "pod": map[string]interface{}{"selector": map[string]interface{}{"app": "vault"}},
		"policy": map[string]interface{}{"requesters": map[string]interface{}{"minTier": "developer"}, "maxDuration": "1h"}})
	return e
}

func (e *env) namespace(name, org string) {
	o := &unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": "v1", "kind": "Namespace"}}
	o.SetName(name)
	o.SetLabels(map[string]string{"catalyst.openova.io/organization": org})
	e.cache.set(o)
}

// seed writes the file of an object and, unless fileOnly, the primary
// region's object carrying the same change (applied).
func (e *env) seed(o *unstructured.Unstructured, plural string, fileOnly bool) {
	e.t.Helper()
	ann := map[string]string{intent.ChangeIDAnnotation: "seed-" + o.GetName()}
	for k, v := range o.GetAnnotations() {
		ann[k] = v
	}
	o.SetAnnotations(ann)
	o.SetLabels(map[string]string{intent.ManagedByLabel: intent.ManagedByValue})
	b, err := intent.Serialize(o)
	if err != nil {
		e.t.Fatal(err)
	}
	path := pathOf(testFQDN, plural, o.GetNamespace(), o.GetName())
	e.git.Put(intent.OfferRepo, path, b)
	e.git.mu.Lock()
	e.git.paths[path] = [3]string{strings.ToLower(o.GetKind()), o.GetNamespace(), o.GetName()}
	e.git.mu.Unlock()
	if !fileOnly {
		o.SetGeneration(1)
		e.cache.set(o)
	}
}

func (e *env) target(ns, name string, spec map[string]interface{}) {
	o := &unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": apiVersion, "kind": kindTarget, "spec": spec,
		"status": map[string]interface{}{"observedGeneration": int64(1), "conditions": []interface{}{map[string]interface{}{"type": "Ready", "status": "True", "reason": "Ready", "message": "", "lastTransitionTime": "2026-11-01T00:00:00Z"}}}}}
	o.SetNamespace(ns)
	o.SetName(name)
	e.seed(o, pluralTargets, false)
}

// grantOpt is a grant of subject on target whose window runs from from to to,
// relative to now.
type grantOpt struct {
	target, subject string
	from, to        time.Duration
	approvals       []string
	suspended       string
	forced          bool
	phase, reason   string // the controller's status at generation 1; "" for none
	fileOnly        bool
	cacheOnly       bool
	helm            bool
}

func (e *env) grant(ns, name string, g grantOpt) {
	e.t.Helper()
	spec := map[string]interface{}{"targetRef": map[string]interface{}{"name": g.target}, "subject": map[string]interface{}{"email": g.subject},
		"reason": "reading the orders table for a support case", "window": map[string]interface{}{
			"notBefore": e.now.Add(g.from).Format(time.RFC3339), "notAfter": e.now.Add(g.to).Format(time.RFC3339)}}
	if len(g.approvals) > 0 {
		var list []interface{}
		for _, by := range g.approvals {
			list = append(list, map[string]interface{}{"by": by, "at": e.now.Add(g.from).Format(time.RFC3339)})
		}
		spec["approvals"] = list
	}
	if g.suspended != "" {
		spec["suspended"], spec["suspendReason"] = true, g.suspended
	}
	o := &unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": apiVersion, "kind": kindGrant, "spec": spec}}
	o.SetNamespace(ns)
	o.SetName(name)
	if g.forced {
		o.SetAnnotations(map[string]string{"access.openova.io/approval-forced": "true"})
	}
	if g.cacheOnly {
		o.SetGeneration(1)
		e.cache.set(o)
		return
	}
	e.seed(o, pluralGrants, g.fileOnly)
	if g.helm {
		// a file, and an object of the same name that Helm holds, not Flux
		h := e.cache.Get(testCluster, "accessgrant", ns, name)
		h.SetLabels(map[string]string{"app.kubernetes.io/managed-by": "Helm"})
		e.cache.set(h)
	}
	if g.phase != "" && !g.fileOnly {
		e.cache.status(ns, name, g.phase, g.reason)
	}
}

// do calls a route as who, with the header pairs hdr, and returns the
// status, the header and the decoded body.
func (e *env) do(who *auth.Claims, method, path string, body any, hdr ...string) (int, http.Header, map[string]any) {
	e.t.Helper()
	raw := []byte{}
	if body != nil {
		raw, _ = json.Marshal(body)
	}
	req := httptest.NewRequest(method, "/api/v1/sovereigns/s1/access"+path, bytes.NewReader(raw))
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

// file reads the grant or target file of the in-memory Gitea; nil when absent.
func (e *env) file(plural, ns, name string) map[string]interface{} {
	e.t.Helper()
	b, _, err := e.git.Read(context.Background(), gitwrite.FleetIntent(testFQDN), intent.OfferRepo, pathOf(testFQDN, plural, ns, name))
	if err != nil {
		return nil
	}
	m := map[string]interface{}{}
	if err := yaml.Unmarshal(b, &m); err != nil {
		e.t.Fatal(err)
	}
	return m
}

// waitApplied waits until the primary region holds grant ns/name with change id.
func (e *env) waitApplied(kind, ns, name, id string) {
	e.t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if o := e.cache.Get(testCluster, kind, ns, name); o != nil && o.GetAnnotations()[intent.ChangeIDAnnotation] == id {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	e.t.Fatalf("%s %s/%s never carried change %s", kind, ns, name, id)
}

func person(email, tier string) *auth.Claims { return &auth.Claims{Email: email, Tier: tier} }

var (
	owner    = person("owner@example.org", "owner")
	admin    = person("admin@example.org", "admin")
	admin2   = person("admin2@example.org", "admin")
	operator = person("op@example.org", "operator")
	dev      = person("dev@example.org", "developer")
	viewer   = person("viewer@example.org", "viewer")
	realmOp  = &auth.Claims{Email: "realm@example.org", RealmAccess: auth.RealmAccess{Roles: []string{"catalyst-operator"}}}
	orgDev   = &auth.Claims{Email: "orgdev@example.org", Tier: "developer", Org: "acme"}
	orgAdmin = &auth.Claims{Email: "orgadmin@example.org", Tier: auth.OrgScopedTier, Org: "acme"}
	agent    = &auth.Claims{Email: "bot@example.org", Tier: "admin", Typ: "agent"}
)
