package orgconsole

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// orgCR builds a minimal Organization object with the fields FromOrgCR reads.
func orgCR(slug, parentDomain, subdomain, tenantID string) *unstructured.Unstructured {
	spec := map[string]any{"slug": slug}
	if parentDomain != "" {
		tp := map[string]any{"parentDomain": parentDomain}
		if subdomain != "" {
			tp["subdomain"] = subdomain
		}
		spec["tenantPublic"] = tp
	}
	meta := map[string]any{"name": slug}
	if tenantID != "" {
		meta["labels"] = map[string]any{"openova.io/tenant-id": tenantID}
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "orgs.openova.io/v1",
		"kind":       "Organization",
		"metadata":   meta,
		"spec":       spec,
	}}
}

func TestFromOrgCR(t *testing.T) {
	t.Run("pool-parent Org → tenant_kind=org registration", func(t *testing.T) {
		reg, ok := FromOrgCR(orgCR("acme", "omani.works", "", "tnt-123"))
		if !ok {
			t.Fatal("expected a registration for a pool-parent Org")
		}
		want := store.TenantRegistration{
			Host:                  "console.acme.omani.works",
			TenantID:              "tnt-123",
			TenantKind:            store.TenantKindOrg,
			KeycloakRealmURL:      "https://keycloak.acme.omani.works/realms/org-acme",
			KeycloakClientID:      "catalyst-ui",
			OrganizationNamespace: "acme",
			OrgKeycloakAdminURL:   "http://keycloak-acme.acme.svc:8080",
			OrgKeycloakRealmName:  "org-acme",
		}
		if reg != want {
			t.Errorf("registration:\n got %+v\nwant %+v", reg, want)
		}
	})
	t.Run("explicit subdomain overrides slug in host", func(t *testing.T) {
		reg, ok := FromOrgCR(orgCR("acme", "omani.works", "shop", "tnt-1"))
		if !ok || reg.Host != "console.shop.omani.works" || reg.OrgKeycloakAdminURL != "http://keycloak-shop.acme.svc:8080" {
			t.Errorf("got %+v, %v", reg, ok)
		}
	})
	t.Run("missing tenant-id label falls back to slug", func(t *testing.T) {
		reg, ok := FromOrgCR(orgCR("acme", "omani.works", "", ""))
		if !ok || reg.TenantID != "acme" {
			t.Errorf("tenant_id fallback: got %+v, %v", reg, ok)
		}
	})
	t.Run("no slug field reads the name", func(t *testing.T) {
		obj := orgCR("acme", "omani.works", "", "t")
		delete(obj.Object["spec"].(map[string]any), "slug")
		if reg, ok := FromOrgCR(obj); !ok || reg.OrganizationNamespace != "acme" {
			t.Errorf("got %+v, %v", reg, ok)
		}
	})
	t.Run("single-domain Org (no parentDomain) → no registration", func(t *testing.T) {
		if _, ok := FromOrgCR(orgCR("acme", "", "", "tnt-1")); ok {
			t.Error("expected no registration for an Org without a pool parentDomain")
		}
	})
	t.Run("invalid slug → no registration", func(t *testing.T) {
		if _, ok := FromOrgCR(orgCR("1bad", "omani.works", "", "t")); ok {
			t.Error("expected no registration for an invalid slug")
		}
	})
}

func record(id, sub string, state store.OrganizationProvisionState) store.OrganizationProvisionRecord {
	return store.OrganizationProvisionRecord{
		OrganizationID: id, Subdomain: sub, ParentDomain: "omani.homes",
		TenantNamespace: sub, State: state,
	}
}

func host(rec store.OrganizationProvisionRecord) string {
	if rec.Subdomain == "" {
		return ""
	}
	return "console." + rec.Subdomain + "." + rec.ParentDomain
}

func TestFromRecord(t *testing.T) {
	rec := record("tnt-9", "beta", store.STSDone)
	reg, ok := FromRecord(rec, " Console.Beta.Omani.Homes ")
	want := store.TenantRegistration{
		Host:                  "console.beta.omani.homes",
		TenantID:              "tnt-9",
		TenantKind:            store.TenantKindOrg,
		KeycloakRealmURL:      "https://keycloak.beta.omani.homes/realms/org-beta",
		KeycloakClientID:      "catalyst-ui",
		OrganizationNamespace: "beta",
		OrgKeycloakAdminURL:   "http://keycloak-beta.beta.svc:8080",
		OrgKeycloakRealmName:  "org-beta",
	}
	if !ok || reg != want {
		t.Errorf("registration:\n got %+v, %v\nwant %+v", reg, ok, want)
	}
	rec.ParentDomain, rec.OTECHFQDN = "", "omantel.biz"
	if reg, _ := FromRecord(rec, "console.beta.omantel.biz"); reg.KeycloakRealmURL != "https://keycloak.beta.omantel.biz/realms/org-beta" {
		t.Errorf("a single-domain record's realm lives under the Sovereign: %q", reg.KeycloakRealmURL)
	}
	if _, ok := FromRecord(rec, " "); ok {
		t.Error("a record without a console host is not indexed")
	}
	rec.OrganizationID = ""
	if _, ok := FromRecord(rec, "console.beta.omantel.biz"); ok {
		t.Error("a record without an Organization is not indexed")
	}
}

func lister(items ...*unstructured.Unstructured) func(context.Context) ([]unstructured.Unstructured, error) {
	return func(context.Context) ([]unstructured.Unstructured, error) {
		out := make([]unstructured.Unstructured, 0, len(items))
		for _, o := range items {
			out = append(out, *o.DeepCopy())
		}
		return out, nil
	}
}

func TestRebuild(t *testing.T) {
	ctx := context.Background()
	recs := []store.OrganizationProvisionRecord{
		record("tnt-a", "alpha", store.STSTenantRegistered),
		record("tnt-b", "beta", store.STSDone),
		record("tnt-gone", "gone", store.STSDeleted),
		record("tnt-early", "early", store.STSKeycloakClientsProvisioned),
	}
	gone := orgCR("gone", "omani.works", "", "tnt-gone")
	ending := orgCR("ending", "omani.works", "", "tnt-end")
	now := metav1.NewTime(time.Now())
	ending.SetDeletionTimestamp(&now)
	src := Sources{
		Records:       func() []store.OrganizationProvisionRecord { return recs },
		Organizations: lister(orgCR("acme", "omani.works", "", "tnt-acme"), gone, ending, orgCR("alpha", "omani.homes", "", "tnt-cr")),
		ConsoleHost:   host,
	}
	x := New()
	items, listed, err := x.Rebuild(ctx, src)
	if err != nil || !listed || len(items) != 4 {
		t.Fatalf("Rebuild = %d items, listed %v, err %v", len(items), listed, err)
	}
	got := map[string]string{}
	for _, r := range x.List() {
		got[r.Host] = r.TenantID
	}
	want := map[string]string{
		"console.acme.omani.works":  "tnt-acme",
		"console.alpha.omani.homes": "tnt-cr", // the object wins over the record
		"console.beta.omani.homes":  "tnt-b",
	}
	if len(got) != len(want) {
		t.Fatalf("index = %v, want %v", got, want)
	}
	for h, id := range want {
		if got[h] != id {
			t.Errorf("index[%s] = %q, want %q (index %v)", h, got[h], id, got)
		}
	}

	t.Run("a failed list keeps the index", func(t *testing.T) {
		bad := src
		bad.Organizations = func(context.Context) ([]unstructured.Unstructured, error) { return nil, errors.New("apiserver down") }
		if _, _, err := x.Rebuild(ctx, bad); err == nil {
			t.Fatal("a failed list must return its error")
		}
		if len(x.List()) != 3 {
			t.Errorf("the index changed on a failed list: %v", x.List())
		}
	})
	t.Run("no source leaves the index", func(t *testing.T) {
		if _, listed, err := x.Rebuild(ctx, Sources{}); listed || err != nil || len(x.List()) != 3 {
			t.Errorf("listed %v err %v index %v", listed, err, x.List())
		}
	})
	t.Run("records alone rebuild without a list", func(t *testing.T) {
		_, listed, err := x.Rebuild(ctx, Sources{Records: src.Records, ConsoleHost: host})
		if listed || err != nil || len(x.List()) != 2 {
			t.Errorf("listed %v err %v index %v", listed, err, x.List())
		}
		if _, ok := x.Get(" CONSOLE.ALPHA.omani.homes"); !ok {
			t.Error("Get is case-insensitive")
		}
	})
	t.Run("a nil index is a no-op", func(t *testing.T) {
		var nx *Index
		if _, listed, err := nx.Rebuild(ctx, src); listed || err != nil {
			t.Error("a nil index rebuilds nothing")
		}
		if _, ok := nx.Get("console.acme.omani.works"); ok || nx.List() != nil {
			t.Error("a nil index knows nothing")
		}
	})
}

func TestReplaceDropsIncompleteEntries(t *testing.T) {
	x := New()
	x.Replace([]store.TenantRegistration{
		{Host: " ", TenantID: "t"},
		{Host: "console.a.b", TenantID: " "},
		{Host: "Console.Ok.B", TenantID: "t1"},
		{Host: "console.ok.b", TenantID: "t2"},
	})
	l := x.List()
	if len(l) != 1 || l[0].Host != "console.ok.b" || l[0].TenantID != "t2" {
		t.Errorf("index = %+v", l)
	}
}

func TestEnsure(t *testing.T) {
	ctx := context.Background()
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	calls := 0
	src := Sources{Organizations: func(c context.Context) ([]unstructured.Unstructured, error) {
		calls++
		return lister(orgCR("acme", "omani.works", "", "t"))(c)
	}}
	x := New()
	if !x.Ensure(ctx, "CONSOLE.acme.omani.works ", src, quiet) || calls != 1 {
		t.Fatalf("an unknown host rebuilds once and is found (calls %d)", calls)
	}
	if !x.Ensure(ctx, "console.acme.omani.works", src, quiet) || calls != 1 {
		t.Errorf("a known host does not rebuild (calls %d)", calls)
	}
	if x.Ensure(ctx, "console.other.omani.works", src, quiet) || calls != 2 {
		t.Errorf("a host no source names is refused after one rebuild (calls %d)", calls)
	}
	if x.Ensure(ctx, "  ", src, quiet) || calls != 2 {
		t.Error("an empty host is refused without a rebuild")
	}
	bad := Sources{Organizations: func(context.Context) ([]unstructured.Unstructured, error) { return nil, errors.New("down") }}
	if x.Ensure(ctx, "console.new.omani.works", bad, nil) {
		t.Error("a failed rebuild refuses")
	}
	var nx *Index
	if nx.Ensure(ctx, "console.acme.omani.works", src, quiet) {
		t.Error("a nil index refuses")
	}
}

// fakeSource hands Run a channel the test drives.
type fakeSource struct {
	ch        chan k8scache.Event
	user      string
	kinds     map[string]struct{}
	cancelled bool
}

func (f *fakeSource) Subscribe(user string, kinds map[string]struct{}) (<-chan k8scache.Event, func()) {
	f.user, f.kinds = user, kinds
	return f.ch, func() { f.cancelled = true }
}

// counter counts passes and lets the test wait for one.
type counter struct {
	mu   sync.Mutex
	n    int
	tick chan struct{}
	hold chan struct{}
}

func (c *counter) pass(context.Context) {
	if c.hold != nil {
		<-c.hold
	}
	c.mu.Lock()
	c.n++
	c.mu.Unlock()
	c.tick <- struct{}{}
}

func (c *counter) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n
}

func wait(t *testing.T, c *counter) {
	t.Helper()
	select {
	case <-c.tick:
	case <-time.After(5 * time.Second):
		t.Fatal("no pass")
	}
}

func TestRunPassesOnEventsWithoutAPoll(t *testing.T) {
	src := &fakeSource{ch: make(chan k8scache.Event, 16)}
	c := &counter{tick: make(chan struct{}, 16)}
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { Run(ctx, src, c.pass); close(done) }()

	wait(t, c) // the first pass runs at once
	if src.user != subscriber {
		t.Errorf("subscribed as %q", src.user)
	}
	if _, ok := src.kinds["organization"]; !ok || len(src.kinds) != 3 {
		t.Errorf("kinds = %v, want organization, namespace and environment", src.kinds)
	}
	if _, ok := src.kinds["environment"]; !ok {
		t.Errorf("kinds = %v: the initial Applications of a held record wait for its Environment", src.kinds)
	}

	src.ch <- k8scache.Event{Kind: "organization", Type: k8scache.EventModified}
	wait(t, c)
	src.ch <- k8scache.Event{Kind: "namespace", Type: k8scache.EventAdded}
	wait(t, c)
	src.ch <- k8scache.Event{Kind: "environment", Type: k8scache.EventAdded}
	wait(t, c)

	// A namespace that changes or goes away, or another kind, is not a pass.
	src.ch <- k8scache.Event{Kind: "namespace", Type: k8scache.EventModified}
	src.ch <- k8scache.Event{Kind: "namespace", Type: k8scache.EventDeleted}
	src.ch <- k8scache.Event{Kind: "pod", Type: k8scache.EventAdded}
	src.ch <- k8scache.Event{Kind: "organization", Type: k8scache.EventDeleted}
	wait(t, c)
	select {
	case <-c.tick:
		t.Fatal("a burst with one relevant event made more than one pass")
	case <-time.After(100 * time.Millisecond):
	}
	if c.count() != 5 {
		t.Errorf("passes = %d, want 5", c.count())
	}
	stop()
	<-done
	if !src.cancelled {
		t.Error("Run did not cancel its subscription")
	}
}

func TestRunCoalescesQueuedEvents(t *testing.T) {
	src := &fakeSource{ch: make(chan k8scache.Event, 16)}
	c := &counter{tick: make(chan struct{}, 16), hold: make(chan struct{})}
	done := make(chan struct{})
	go func() { Run(context.Background(), src, c.pass); close(done) }()

	// The first pass is held while five events queue up.
	for i := 0; i < 5; i++ {
		src.ch <- k8scache.Event{Kind: "organization", Type: k8scache.EventAdded}
	}
	c.hold <- struct{}{}
	wait(t, c)
	c.hold <- struct{}{}
	wait(t, c)
	close(src.ch) // a closed channel ends Run
	<-done
	if c.count() != 2 {
		t.Errorf("passes = %d, want 2: the queued events take one pass", c.count())
	}
}

// TestRelevant — a pass answers every event of an Organization object and a
// namespace or an Environment that was added; one that changes or goes away,
// and any other kind, makes no pass.
func TestRelevant(t *testing.T) {
	for _, tc := range []struct {
		kind string
		typ  k8scache.EventType
		want bool
	}{
		{"organization", k8scache.EventAdded, true},
		{"organization", k8scache.EventModified, true},
		{"organization", k8scache.EventDeleted, true},
		{"namespace", k8scache.EventAdded, true},
		{"namespace", k8scache.EventModified, false},
		{"namespace", k8scache.EventDeleted, false},
		{"environment", k8scache.EventAdded, true},
		{"environment", k8scache.EventModified, false},
		{"environment", k8scache.EventDeleted, false},
		{"pod", k8scache.EventAdded, false},
	} {
		if got := relevant(k8scache.Event{Kind: tc.kind, Type: tc.typ}); got != tc.want {
			t.Errorf("relevant(%s %s) = %v, want %v", tc.kind, tc.typ, got, tc.want)
		}
	}
}

func TestRunWithoutSourcePassesOnce(t *testing.T) {
	c := &counter{tick: make(chan struct{}, 4)}
	Run(context.Background(), nil, c.pass)
	if c.count() != 1 {
		t.Errorf("passes = %d, want 1", c.count())
	}
}

// The sign-in bridge follows only a host of the index, written as the index
// writes it, that is the console of an Organization and serves the step.
func TestServesSignInStep(t *testing.T) {
	const console = "console.acme.pool.test"
	x := New()
	if x.ServesSignInStep(console) || (*Index)(nil).ServesSignInStep(console) {
		t.Fatal("a host was accepted without an index")
	}
	x.Replace([]store.TenantRegistration{
		{Host: console, TenantID: "tnt-acme", TenantKind: store.TenantKindOrg, ServesSignInStep: true},
		{Host: "console.old.pool.test", TenantID: "tnt-old", TenantKind: store.TenantKindOrg},
		{Host: "console.site.test", TenantID: "site", TenantKind: "sovereign", ServesSignInStep: true},
	})
	for host, want := range map[string]bool{
		console:                  true,
		"console.old.pool.test":  false,
		"console.site.test":      false,
		"console.other.test":     false,
		console + ":443":         false,
		console + "/x":           false,
		console + "@evil.test":   false,
		" " + console:            false,
		"CONSOLE.acme.pool.test": false,
		"":                       false,
	} {
		if got := x.ServesSignInStep(host); got != want {
			t.Errorf("%q: %v, want %v", host, got, want)
		}
	}
}

// An Organization on its own domain is known from its pipeline record: its
// console is indexed, but the platform writes no route for that name and its
// owner decides where it points, so no browser is sent there by the bridge. The
// same holds for a record of a pool host without an Organization object.
func TestServesSignInStep_NeverFromARecordAlone(t *testing.T) {
	own := record("tnt-own", "shop", store.STSDone)
	own.DomainMode, own.BYODomain = store.OrganizationDomainBYO, "customer.test"
	src := Sources{
		Records: func() []store.OrganizationProvisionRecord {
			return []store.OrganizationProvisionRecord{own, record("tnt-b", "beta", store.STSDone)}
		},
		// The object of the own-domain Organization serves its pool host.
		Organizations: lister(served(orgCR("shop", "omani.homes", "", "tnt-own"), 1, 1, "True", "True")),
		ConsoleHost: func(rec store.OrganizationProvisionRecord) string {
			if rec.DomainMode == store.OrganizationDomainBYO {
				return "console." + rec.BYODomain
			}
			return host(rec)
		},
	}
	x := New()
	if _, _, err := x.Rebuild(context.Background(), src); err != nil {
		t.Fatal(err)
	}
	for h, want := range map[string]bool{
		"console.customer.test":    false,
		"console.beta.omani.homes": false,
		"console.shop.omani.homes": true,
	} {
		if _, known := x.Get(h); !known {
			t.Errorf("%s is not indexed", h)
		}
		if got := x.ServesSignInStep(h); got != want {
			t.Errorf("%s: %v, want %v", h, got, want)
		}
	}
}

// served writes the status the organization-controller writes: the two
// conditions the index reads ("" leaves one out) for the generation it saw.
func served(obj *unstructured.Unstructured, generation, seen int64, route, tls string) *unstructured.Unstructured {
	obj.SetGeneration(generation)
	conds := []any{map[string]any{"type": "Ready", "status": "False"}}
	for typ, status := range map[string]string{"ConsoleRouteReady": route, "TLSReady": tls} {
		if status != "" {
			conds = append(conds, map[string]any{"type": typ, "status": status})
		}
	}
	obj.Object["status"] = map[string]any{"observedGeneration": seen, "conditions": conds}
	return obj
}

// The Organization's object says that its host answers the step; nothing less
// than the route and the certificate, both for the present spec, counts.
func TestServesSignInStep_ReadsTheOrganizationsStatus(t *testing.T) {
	const console = "console.acme.pool.test"
	org := func() *unstructured.Unstructured { return orgCR("acme", "pool.test", "", "t") }
	for name, tc := range map[string]struct {
		obj  *unstructured.Unstructured
		want bool
	}{
		"route and certificate in place":                   {served(org(), 3, 3, "True", "True"), true},
		"no status yet":                                    {org(), false},
		"a controller that does not write the step":        {served(org(), 3, 3, "", "True"), false},
		"the route is missing in a region":                 {served(org(), 3, 3, "False", "True"), false},
		"no certificate served":                            {served(org(), 3, 3, "True", "False"), false},
		"no word on the certificate":                       {served(org(), 3, 3, "True", ""), false},
		"the status is of an earlier spec (another host?)": {served(org(), 4, 3, "True", "True"), false},
	} {
		t.Run(name, func(t *testing.T) {
			x := New()
			if _, _, err := x.Rebuild(context.Background(), Sources{Organizations: lister(tc.obj)}); err != nil {
				t.Fatal(err)
			}
			if got := x.ServesSignInStep(console); got != tc.want {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}
