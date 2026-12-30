package compliance_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kfake "k8s.io/client-go/kubernetes/fake"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance/adapters"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// The access signals of route R18 (CMP-155): per region, the grants active
// now, the targets whose policy requires no approval and the session findings
// without a disposition, read from the cache, each a count, not installed, or
// not known with its reason; shown beside the region, never scored. A signal
// that is not measured carries no number, never a 0.

var accessKinds = []string{"accessgrant", "accesstarget", "accesssession"}

// clockAt is the resolver of the cache with its clock at at, so that a grant
// whose window starts or ends at at is read at that very instant.
type clockAt struct {
	*compliance.CacheResolver
	at time.Time
}

func (c clockAt) Now() time.Time { return c.at }

func grant(name, phase string, suspended any, from, to string) map[string]any {
	spec := map[string]any{"window": map[string]any{"notBefore": from, "notAfter": to}}
	if suspended != nil {
		spec["suspended"] = suspended
	}
	return map[string]any{"metadata": map[string]any{"namespace": "acme", "name": name}, "spec": spec, "status": map[string]any{"phase": phase}}
}

func target(name string, approval map[string]any) map[string]any {
	policy := map[string]any{}
	if approval != nil {
		policy["approval"] = approval
	}
	return map[string]any{"metadata": map[string]any{"namespace": "acme", "name": name}, "spec": map[string]any{"policy": policy}}
}

func session(name string, findings ...any) map[string]any {
	o := map[string]any{"metadata": map[string]any{"namespace": "acme", "name": name}}
	if findings != nil {
		o["status"] = map[string]any{"review": map[string]any{"findings": findings}}
	}
	return o
}

// definition is a definition of the kind of plural in group whose versions
// are the pairs of versions, a name and whether it is served, in their order.
func definition(group, plural string, versions ...any) map[string]any {
	vs := []any{}
	for i := 0; i+1 < len(versions); i += 2 {
		vs = append(vs, map[string]any{"name": versions[i], "served": versions[i+1]})
	}
	return map[string]any{"apiVersion": "apiextensions.k8s.io/v1", "kind": "CustomResourceDefinition", "metadata": map[string]any{"name": plural + "." + group}, "spec": map[string]any{
		"group": group, "names": map[string]any{"plural": plural}, "versions": vs,
	}}
}

// servedDefinitions are the definitions of the three access kinds at the
// version the API reads them by; the sessions' serves it second, after a
// version it no longer serves.
func servedDefinitions() []map[string]any {
	return []map[string]any{
		definition("access.openova.io", "accessgrants", "v1alpha1", true),
		definition("access.openova.io", "accesstargets", "v1alpha1", true),
		definition("access.openova.io", "accesssessions", "v1beta1", false, "v1alpha1", true),
	}
}

// accessStore is a cache of cluster c1 that lists listed and holds the
// definitions of the access kinds and the access objects of the counted case:
// 3 grants active at now, 3 targets without approval, 4 findings without a
// disposition.
func accessStore(now time.Time, listed map[string]bool) *regionStore {
	s := &regionStore{objs: map[string]map[string][]*unstructured.Unstructured{}, listed: map[string]map[string]bool{"c1": listed}}
	at := func(d time.Duration) string { return now.Add(d).Format(time.RFC3339) }
	for _, g := range []map[string]any{
		grant("active", "Active", nil, at(-time.Hour), at(time.Hour)),
		grant("active-not-suspended", "Active", false, at(-time.Minute), at(time.Minute)),
		grant("starts-now", "Active", nil, at(0), at(time.Hour)), // the window holds its first instant
		grant("ends-now", "Active", nil, at(-time.Hour), at(0)),  // and not its last
		grant("suspended", "Active", true, at(-time.Hour), at(time.Hour)),
		grant("window-ended", "Active", nil, at(-3*time.Hour), at(-time.Hour)),
		grant("window-later", "Active", nil, at(time.Hour), at(2*time.Hour)),
		grant("scheduled", "Scheduled", nil, at(-time.Hour), at(time.Hour)),
		grant("expired", "Expired", nil, at(-time.Hour), at(time.Hour)),
		grant("window-unreadable", "Active", nil, "yesterday", at(time.Hour)),
	} {
		s.add("c1", "accessgrant", g)
	}
	for _, tg := range []map[string]any{
		target("open", map[string]any{"required": false}),
		target("open-too", map[string]any{"required": false, "approvers": []any{"ops"}}),
		target("open-third", map[string]any{"required": false}),
		target("approved", map[string]any{"required": true}),
		target("default", nil), // the kind's default: approval is required
	} {
		s.add("c1", "accesstarget", tg)
	}
	disposed := map[string]any{"disposition": map[string]any{"by": "ops", "decision": "confirmed"}}
	s.add("c1", "accesssession", session("reviewed", map[string]any{"rule": "a"}, disposed, map[string]any{"rule": "b", "disposition": nil}))
	s.add("c1", "accesssession", session("unreviewed"))
	s.add("c1", "accesssession", session("open", map[string]any{"rule": "c"}, map[string]any{"rule": "d"}, disposed))
	for _, d := range servedDefinitions() {
		s.add("c1", k8scache.KindCustomResourceDefinition, d)
	}
	return s
}

// accessModel is the read model of the API over store, with its adapters as
// the handler builds them and its clock at now.
func accessModel(store compliance.Lister, now time.Time) *compliance.ReadModel {
	rm := compliance.NewReadModel(nil, clockAt{compliance.NewCacheResolver(store), now},
		adapters.PolicyReport{}, adapters.Evaluator{}, adapters.Vulnerability{Store: store},
		adapters.ConfigAudit{}, adapters.ExposedSecret{Store: store}, adapters.RBAC{})
	if store != nil {
		rm = rm.ReadModelsFrom(store)
	}
	return rm
}

// accessGet answers path for cluster c1 over rm.
func accessGet(t *testing.T, rm *compliance.ReadModel, path string) map[string]any {
	t.Helper()
	r := chi.NewRouter()
	compliance.Register(r, compliance.Deps{Target: func(*http.Request) (compliance.Target, bool) {
		return compliance.Target{Cluster: "c1", Model: rm, Stream: compliance.NewStream(8), Clusters: func() []string { return []string{"c1"} }}, true
	}})
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/sovereigns/s1/compliance"+path, nil))
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("GET %s: HTTP %d, body %q: %v", path, rec.Code, rec.Body.String(), err)
	}
	return body
}

// plainStore is a cache that does not report what it has listed; brokenStore
// is one whose list of the grants fails.
type plainStore struct{ s *regionStore }

func (p plainStore) List(c, k string, sel labels.Selector) ([]*unstructured.Unstructured, time.Duration, error) {
	return p.s.List(c, k, sel)
}

type brokenStore struct{ *regionStore }

func (b brokenStore) List(c, k string, sel labels.Selector) ([]*unstructured.Unstructured, time.Duration, error) {
	if k == "accessgrant" {
		return nil, 0, errors.New("the informer is closed")
	}
	return b.regionStore.List(c, k, sel)
}

// startedStore is a cache whose informers of the access kinds have started and
// not finished their first list: as the Factory does, it lists what they hold
// so far while its report of what it has listed has no key for them yet.
type startedStore struct{ *regionStore }

func (s startedStore) List(c, k string, sel labels.Selector) ([]*unstructured.Unstructured, time.Duration, error) {
	if slices.Contains(accessKinds, k) {
		return s.objs[c][k], 0, nil
	}
	return s.regionStore.List(c, k, sel)
}

// accessOf answers the access signals of row c1 of route R18 over rm:
// grantsActive, targetsNoApproval, findingsUndisposed.
func accessOf(t *testing.T, rm *compliance.ReadModel) [3]map[string]any {
	t.Helper()
	c1 := row(accessGet(t, rm, "/clusters")["items"], "cluster", "c1")
	access, _ := c1["access"].(map[string]any)
	got := [3]map[string]any{}
	for i, f := range []string{"grantsActive", "targetsNoApproval", "findingsUndisposed"} {
		got[i], _ = access[f].(map[string]any)
	}
	return got
}

func counted(n float64) map[string]any {
	return map[string]any{"state": "counted", "count": n, "reason": ""}
}

func notCounted(state, reason string) map[string]any {
	return map[string]any{"state": state, "count": nil, "reason": reason}
}

func each(f func(kind string) map[string]any) [3]map[string]any {
	return [3]map[string]any{f("accessgrant"), f("accesstarget"), f("accesssession")}
}

func notInstalled(kind string) map[string]any {
	return notCounted("not-installed", kind+" is not installed in this region")
}

// allListed is the report of a cache that has listed the access kinds and the
// definitions.
func allListed() map[string]bool {
	return map[string]bool{"accessgrant": true, "accesstarget": true, "accesssession": true, "customresourcedefinition": true}
}

func without(listed map[string]bool, drop ...string) map[string]bool {
	out := map[string]bool{}
	for k, v := range listed {
		if !slices.Contains(drop, k) {
			out[k] = v
		}
	}
	return out
}

func TestEveryAnswerOfTheAccessSignals(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	all := allListed()
	unserved := accessStore(now, without(all, accessKinds...))
	unserved.objs["c1"][k8scache.KindCustomResourceDefinition] = nil
	for _, d := range []map[string]any{
		definition("kyverno.io", "policyreports", "v1alpha1", true),
		definition("access.openova.io", "accessgrants", "v1alpha1", false),
		definition("access.openova.io", "accesstargets", "v1beta1", true),
		definition("other.example.io", "accesssessions", "v1alpha1", true),
		definition("access.openova.io", "accessreviews", "v1alpha1", true),
	} {
		unserved.add("c1", k8scache.KindCustomResourceDefinition, d)
	}
	empty := &regionStore{objs: map[string]map[string][]*unstructured.Unstructured{}, listed: map[string]map[string]bool{"c1": all}}
	for _, d := range servedDefinitions() {
		empty.add("c1", k8scache.KindCustomResourceDefinition, d)
	}
	notListed := without(all)
	for _, k := range accessKinds {
		notListed[k] = false
	}
	for _, tc := range []struct {
		name  string
		store compliance.Lister
		want  [3]map[string]any // grantsActive, targetsNoApproval, findingsUndisposed
	}{
		{"counted", accessStore(now, all), [3]map[string]any{counted(3), counted(3), counted(4)}},
		{"counted in a cache that does not report its lists", plainStore{accessStore(now, all)}, [3]map[string]any{counted(3), counted(3), counted(4)}},
		{"listed and empty", empty, [3]map[string]any{counted(0), counted(0), counted(0)}},
		{"no definition serves the kinds", unserved, each(notInstalled)},
		{"a definition serves the kinds the cache does not hold", accessStore(now, without(all, accessKinds...)), each(func(k string) map[string]any {
			return notCounted("not-known", "The region serves the kind and the cache does not hold it yet: "+k)
		})},
		{"the informers of the kinds started and have not listed", startedStore{accessStore(now, without(all, accessKinds...))}, each(func(k string) map[string]any {
			return notCounted("not-known", "The cache of this region has not listed: "+k)
		})},
		{"the informers of the kinds stopped before they listed", accessStore(now, notListed), each(func(k string) map[string]any {
			return notCounted("not-known", "The cache of this region has not listed: "+k)
		})},
		{"the definitions have not listed", accessStore(now, without(all, k8scache.KindCustomResourceDefinition)), each(func(string) map[string]any {
			return notCounted("not-known", "The cache of this region has not listed: customresourcedefinition")
		})},
		{"the definitions are not read", plainStore{accessStore(now, map[string]bool{})}, each(func(string) map[string]any {
			return notCounted("not-known", "customresourcedefinition: not registered")
		})},
		{"the list of a listed kind fails", brokenStore{accessStore(now, all)}, [3]map[string]any{
			notCounted("not-known", "accessgrant: the informer is closed"), counted(3), counted(4),
		}},
		{"the region is not held", &regionStore{listed: map[string]map[string]bool{}}, each(func(string) map[string]any {
			return notCounted("not-known", "The API holds no cache of this region: its data is not delivered")
		})},
		{"no cache", nil, each(func(string) map[string]any { return notCounted("not-known", "The API reads no cache") })},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := accessOf(t, accessModel(tc.store, now)); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("access of c1 = %v, want %v", got, tc.want)
			}
		})
	}
	// The kinds of the API are its registry: one without the access kinds
	// cannot tell whether a definition serves them. Not parallel: it swaps the
	// registry for the time of the case.
	t.Run("the API registers no access kind", func(t *testing.T) {
		kept := k8scache.DefaultKinds
		t.Cleanup(func() { k8scache.DefaultKinds = kept })
		k8scache.DefaultKinds = slices.DeleteFunc(slices.Clone(kept), func(k k8scache.Kind) bool { return slices.Contains(accessKinds, k.Name) })
		want := each(func(k string) map[string]any {
			return notCounted("not-known", "customresourcedefinition: the API registers no kind "+k)
		})
		if got := accessOf(t, accessModel(accessStore(now, all), now)); !reflect.DeepEqual(got, want) {
			t.Errorf("access of c1 = %v, want %v", got, want)
		}
	})
}

// TestAccessAfterTheDefinitionIsRemoved removes the definitions of the access
// kinds from a region whose cache has listed them, as an uninstall of the
// Blueprint does, and reads the same read model again, without a restart: the
// kinds are not installed, whatever the cache still holds for them.
func TestAccessAfterTheDefinitionIsRemoved(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	for _, tc := range []struct {
		name    string
		cascade bool // the deletes of the access objects reached the cache too
	}{{"the cache still holds the objects", false}, {"the cache holds the kinds empty", true}} {
		t.Run(tc.name, func(t *testing.T) {
			s := accessStore(now, allListed())
			rm := accessModel(s, now)
			if got, want := accessOf(t, rm), [3]map[string]any{counted(3), counted(3), counted(4)}; !reflect.DeepEqual(got, want) {
				t.Fatalf("before the removal, access of c1 = %v, want %v", got, want)
			}
			s.objs["c1"][k8scache.KindCustomResourceDefinition] = nil
			if tc.cascade {
				for _, k := range accessKinds {
					s.objs["c1"][k] = nil
				}
			}
			if got, want := accessOf(t, rm), each(notInstalled); !reflect.DeepEqual(got, want) {
				t.Errorf("after the removal, access of c1 = %v, want %v", got, want)
			}
		})
	}
	t.Run("in the cache of the API", func(t *testing.T) { definitionRemovedFromTheFactory(t, now) })
}

// definitionRemovedFromTheFactory runs the removal against k8scache.Factory
// itself. It holds the fact the read rests on: after the deletes of the
// definitions and of their objects the factory still marks the access kinds
// listed and lists them without an error, so only the definitions tell that
// they are gone.
func definitionRemovedFromTheFactory(t *testing.T, now time.Time) {
	reg, gvrs := k8scache.NewRegistry(), map[string]schema.GroupVersionResource{}
	for _, k := range k8scache.DefaultKinds {
		if k.Name == k8scache.KindCustomResourceDefinition || slices.Contains(accessKinds, k.Name) {
			if err := reg.Add(k); err != nil {
				t.Fatalf("registry: %v", err)
			}
			gvrs[k.Name] = k.GVR
		}
	}
	typed := func(kind string, o map[string]any) runtime.Object {
		o["apiVersion"], o["kind"] = "access.openova.io/v1alpha1", kind
		return &unstructured.Unstructured{Object: o}
	}
	at := func(d time.Duration) string { return now.Add(d).Format(time.RFC3339) }
	objs := []runtime.Object{
		typed("AccessGrant", grant("active", "Active", nil, at(-time.Hour), at(time.Hour))),
		typed("AccessTarget", target("open", map[string]any{"required": false})),
		typed("AccessSession", session("open", map[string]any{"rule": "c"})),
	}
	for _, d := range servedDefinitions() {
		objs = append(objs, &unstructured.Unstructured{Object: d})
	}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		gvrs[k8scache.KindCustomResourceDefinition]: "CustomResourceDefinitionList",
		gvrs["accessgrant"]:                         "AccessGrantList",
		gvrs["accesstarget"]:                        "AccessTargetList",
		gvrs["accesssession"]:                       "AccessSessionList",
	}, objs...)
	core := kfake.NewSimpleClientset()
	core.Resources = []*metav1.APIResourceList{{GroupVersion: "access.openova.io/v1alpha1", APIResources: []metav1.APIResource{
		{Name: "accessgrants", Namespaced: true, Kind: "AccessGrant"},
		{Name: "accesstargets", Namespaced: true, Kind: "AccessTarget"},
		{Name: "accesssessions", Namespaced: true, Kind: "AccessSession"},
	}}}
	f, err := k8scache.NewFactory(k8scache.Config{
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		Registry: reg,
		Clusters: []k8scache.ClusterRef{{ID: "c1", DynamicClient: dyn, CoreClient: core}},
	})
	if err != nil {
		t.Fatalf("NewFactory: %v", err)
	}
	t.Cleanup(f.Stop)
	if err := f.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	// eventually waits for the real informer. The 60 s is a ceiling and
	// never a sleep: the loop ends at the first 20 ms poll that sees done, and
	// the ceiling only bounds a loaded machine's informer, not the outcome.
	eventually := func(what string, done func() bool) {
		t.Helper()
		for deadline := time.Now().Add(60 * time.Second); !done(); time.Sleep(20 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("%s: not within the 60s ceiling", what)
			}
		}
	}
	rm := accessModel(f, now)
	var got [3]map[string]any
	before := [3]map[string]any{counted(1), counted(1), counted(1)}
	eventually("the access objects counted", func() bool { got = accessOf(t, rm); return reflect.DeepEqual(got, before) })

	ctx := context.Background()
	for _, d := range servedDefinitions() {
		name, _, _ := unstructured.NestedString(d, "metadata", "name")
		if err := dyn.Resource(gvrs[k8scache.KindCustomResourceDefinition]).Delete(ctx, name, metav1.DeleteOptions{}); err != nil {
			t.Fatalf("delete the definition %s: %v", name, err)
		}
	}
	for _, o := range objs[:3] { // the cascade of the definitions' delete
		u := o.(*unstructured.Unstructured)
		k := map[string]string{"AccessGrant": "accessgrant", "AccessTarget": "accesstarget", "AccessSession": "accesssession"}[u.GetKind()]
		if err := dyn.Resource(gvrs[k]).Namespace(u.GetNamespace()).Delete(ctx, u.GetName(), metav1.DeleteOptions{}); err != nil {
			t.Fatalf("delete %s %s: %v", k, u.GetName(), err)
		}
	}
	eventually("the cache empty of the definitions and the access objects", func() bool {
		for _, k := range append([]string{k8scache.KindCustomResourceDefinition}, accessKinds...) {
			if objs, _, _ := f.List("c1", k, labels.Everything()); len(objs) != 0 {
				return false
			}
		}
		return true
	})
	for _, k := range accessKinds {
		_, _, err := f.List("c1", k, labels.Everything())
		if listed := f.Synced()["c1"][k]; !listed || err != nil {
			t.Errorf("after its definition's delete the factory marks %s listed %v and lists it with error %v; the read rests on listed true and no error", k, listed, err)
		}
	}
	if got, want := accessOf(t, rm), each(notInstalled); !reflect.DeepEqual(got, want) {
		t.Errorf("after the removal, access of c1 = %v, want %v", got, want)
	}
}

// TestTheAccessSignalsAreNeverScored holds the answers of the posture, checks,
// findings and frameworks equal whether the region holds access objects or
// none, with the access objects given to the read model as the events of the
// cache too.
func TestTheAccessSignalsAreNeverScored(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	all := allListed()
	for _, k := range []string{"compliancemodel", "policyreport", "clusterpolicyreport"} {
		all[k] = true
	}
	with := accessStore(now, all)
	none := &regionStore{objs: map[string]map[string][]*unstructured.Unstructured{}, listed: map[string]map[string]bool{"c1": all}}
	for _, d := range servedDefinitions() {
		none.add("c1", k8scache.KindCustomResourceDefinition, d)
	}
	for _, s := range []*regionStore{with, none} {
		s.add("c1", "compliancemodel", sampleModel(t))
	}
	rmWith, rmNone := accessModel(with, now), accessModel(none, now)
	// The region holds a subject, so an access event answered with the
	// region's subjects is caught below.
	for _, rm := range []*compliance.ReadModel{rmWith, rmNone} {
		rep := policyReport("PolicyReport", "kyverno", "KyvernoValidatingPolicy", "probes-present", "fail", now)
		rm.Apply(k8scache.Event{Cluster: "c1", Kind: "policyreport", Type: k8scache.EventAdded, Object: &unstructured.Unstructured{Object: rep}, At: now})
	}
	if subjects := accessGet(t, rmWith, "/posture")["subjects"]; subjects == nil || subjects == float64(0) {
		t.Fatalf("the posture of c1 counts subjects %v: an access event answered with the region's subjects would pass", subjects)
	}
	events := 0
	for _, k := range accessKinds {
		for _, o := range with.objs["c1"][k] {
			current, gone := rmWith.Apply(k8scache.Event{Cluster: "c1", Kind: k, Type: k8scache.EventAdded, Object: o})
			if len(current)+len(gone) != 0 {
				t.Errorf("the event of %s %s changes the subjects %v, %v", k, o.GetName(), current, gone)
			}
			events++
		}
	}
	if events != 18 {
		t.Fatalf("%d access events given, want 18: the comparison below proves less than it says", events)
	}
	a, b := row(accessGet(t, rmWith, "/clusters")["items"], "cluster", "c1"), row(accessGet(t, rmNone, "/clusters")["items"], "cluster", "c1")
	if reflect.DeepEqual(a["access"], b["access"]) {
		t.Fatalf("the two regions answer the same access signals %v: the comparison below proves nothing", a["access"])
	}
	delete(a, "access")
	delete(b, "access")
	if !reflect.DeepEqual(a, b) {
		t.Errorf("the row of c1 differs beside its access signals:\n%v\n%v", a, b)
	}
	for _, path := range []string{"/posture", "/checks", "/findings", "/frameworks"} {
		if x, y := accessGet(t, rmWith, path), accessGet(t, rmNone, path); !reflect.DeepEqual(x, y) {
			t.Errorf("GET %s differs with the access objects:\n%v\n%v", path, x, y)
		}
	}
}
