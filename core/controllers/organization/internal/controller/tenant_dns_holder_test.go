package controller

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	orgapi "github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
	"github.com/openova-io/openova/core/controllers/pkg/dnsitems"
)

// keptZone is a PowerDNS that keeps its record sets: a REPLACE sets one, a
// DELETE removes it, a GET answers all of them.
type keptZone struct{ sets map[string]poolDNSRRSet }

func newKeptZone(t *testing.T, items client.Reader, rrsets ...string) (*keptZone, *Reconciler) {
	t.Helper()
	z := &keptZone{sets: map[string]poolDNSRRSet{}}
	z.add(t, rrsets...)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			out := []poolDNSRRSet{}
			for _, set := range z.sets {
				out = append(out, set)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"rrsets": out})
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var body struct {
			RRSets []poolDNSRRSet `json:"rrsets"`
		}
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Errorf("PATCH body: %v", err)
		}
		z.apply(body.RRSets)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	localSwitch(t, srv.URL, "k")
	return z, &Reconciler{Log: logr.Discard(), TenantConsoleLBIPv4: "198.51.100.7", DNSItemsReader: items}
}

func (z *keptZone) add(t *testing.T, rrsets ...string) {
	t.Helper()
	var sets []poolDNSRRSet
	if err := json.Unmarshal([]byte("["+strings.Join(rrsets, ",")+"]"), &sets); err != nil {
		t.Fatal(err)
	}
	z.apply(sets)
}

func (z *keptZone) apply(sets []poolDNSRRSet) {
	for _, set := range sets {
		key := zoneKey(set.Type, set.Name)
		if set.ChangeType == "DELETE" {
			delete(z.sets, key)
			continue
		}
		set.ChangeType = ""
		z.sets[key] = set
	}
}

// owners are "<type> <name>=<address> <mark>" of every record set.
func (z *keptZone) owners() []string {
	out := []string{}
	for key, set := range z.sets {
		mark := "-"
		if len(set.Comments) > 0 {
			mark = set.Comments[0].Account
		}
		out = append(out, key+"="+set.Records[0].Content+" "+mark)
	}
	sort.Strings(out)
	return out
}

func (z *keptZone) stands(kind, name string) bool {
	_, ok := z.sets[zoneKey(kind, name)]
	return ok
}

// orgsClient is the API with orgs in it.
func orgsClient(t *testing.T, orgs ...*orgapi.Organization) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := orgapi.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	b := fake.NewClientBuilder().WithScheme(scheme)
	for _, org := range orgs {
		b = b.WithObjects(org.DeepCopyObject().(client.Object))
	}
	return b.Build()
}

// secondOrg is the Organization beta with the subdomain of acme.
func secondOrg() *orgapi.Organization {
	org := customerOrg()
	org.Name, org.Spec.Slug, org.Spec.TenantPublic.Subdomain = "beta", "beta", "Acme"
	return org
}

// Of two Organizations with one domain the one whose marks stand has the names,
// and the other one's pass and end leave them as they are.
func TestTenantDNS_OneOrganizationPerName(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	for name, tc := range map[string]struct {
		acmeAge, betaAge time.Duration
		first            string // the Organization whose pass runs first
		holder           string
	}{
		"the older one passes first":                      {2 * time.Hour, time.Hour, "acme", "acme"},
		"the younger one passes first":                    {2 * time.Hour, time.Hour, "beta", "acme"},
		"the same age, the first by name has the names":   {time.Hour, time.Hour, "beta", "acme"},
		"the younger is the first by name, not the first": {time.Hour, 2 * time.Hour, "acme", "beta"},
	} {
		t.Run(name, func(t *testing.T) {
			z, r := newKeptZone(t, claiming())
			orgs := map[string]*orgapi.Organization{"acme": customerOrg(), "beta": secondOrg()}
			orgs["acme"].CreationTimestamp = metav1.NewTime(now.Add(-tc.acmeAge).Truncate(time.Second))
			orgs["beta"].CreationTimestamp = metav1.NewTime(now.Add(-tc.betaAge).Truncate(time.Second))
			r.Client = orgsClient(t, orgs["acme"], orgs["beta"])
			second := map[string]string{"acme": "beta", "beta": "acme"}[tc.first]
			other := map[string]string{"acme": "beta", "beta": "acme"}[tc.holder]
			conditions := map[string]orgapi.Condition{}
			for _, org := range []string{tc.first, second, tc.first, second} {
				cond, err := r.tenantDNS(ctx, orgs[org])
				if (err != nil) != (org == other) {
					t.Errorf("%s: err %v", org, err)
				}
				conditions[org] = cond
			}
			if c := conditions[tc.holder]; c.Status != "True" {
				t.Errorf("%s: %+v, want True", tc.holder, c)
			}
			if c := conditions[other]; c.Status != "False" || c.Reason != dnsReasonNameHeld || !strings.Contains(c.Message, "Organization "+tc.holder) {
				t.Errorf("%s: %+v, want False with %s naming %s", other, c, dnsReasonNameHeld, tc.holder)
			}
			standing := z.owners()
			if len(standing) != 6 || strings.Count(strings.Join(standing, ","), " "+tc.holder) != 6 {
				t.Fatalf("records %q, want six of %s", standing, tc.holder)
			}
			if _, err := r.teardownTenantDNS(ctx, orgs[other]); err != nil {
				t.Fatal(err)
			}
			if got := z.owners(); !reflect.DeepEqual(got, standing) {
				t.Errorf("after the end of %s: %q, want %q", other, got, standing)
			}
			// The names are free once their holder has gone.
			if _, err := r.teardownTenantDNS(ctx, orgs[tc.holder]); err != nil || len(z.sets) != 0 {
				t.Fatalf("after the end of %s: %q, err %v", tc.holder, z.owners(), err)
			}
			r.Client = orgsClient(t, orgs[other])
			if cond, err := r.tenantDNS(ctx, orgs[other]); err != nil || cond.Status != "True" || len(z.sets) != 6 {
				t.Errorf("%s alone: %+v, err %v, records %q", other, cond, err, z.owners())
			}
		})
	}
}

// Two Organizations that have one domain already: the holder is the one whose
// marks stand, also when it is the younger one, and records without a mark are
// nobody's to delete.
func TestTenantDNS_AStandingDuplicateKeepsTheRecordsItHas(t *testing.T) {
	ctx := context.Background()
	old, young := secondOrg(), customerOrg()
	old.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Hour).Truncate(time.Second))
	young.CreationTimestamp = metav1.NewTime(time.Now().Truncate(time.Second))

	z, r := newKeptZone(t, claiming(), sixSets("acme"))
	r.Client = orgsClient(t, old, young)
	if cond, err := r.tenantDNS(ctx, young); err != nil || cond.Status != "True" {
		t.Errorf("the holder: %+v, err %v", cond, err)
	}
	if cond, err := r.tenantDNS(ctx, old); err == nil || cond.Reason != dnsReasonNameHeld {
		t.Errorf("the other one: %+v, err %v", cond, err)
	}
	if got := z.owners(); strings.Count(strings.Join(got, ","), " acme") != 6 {
		t.Errorf("records %q", got)
	}

	z, r = newKeptZone(t, claiming(), sixSets(""))
	r.Client = orgsClient(t, old, young)
	if _, err := r.teardownTenantDNS(ctx, young); err != nil || len(z.sets) != 6 {
		t.Errorf("err %v, records %q, want the six without a mark left", err, z.owners())
	}
}

// An unreadable list of Organizations writes and deletes nothing.
func TestTenantDNS_UnknownOrganizationsWriteNothing(t *testing.T) {
	z, r := newKeptZone(t, claiming(), sixSets("acme"))
	r.Client = fake.NewClientBuilder().WithScheme(runtime.NewScheme()).Build()
	before := z.owners()
	if cond, err := r.tenantDNS(context.Background(), customerOrg()); err == nil || cond.Status != "False" || cond.Reason != dnsReasonOrgsUnknown {
		t.Errorf("condition %+v, err %v", cond, err)
	}
	if _, err := r.teardownTenantDNS(context.Background(), customerOrg()); err == nil {
		t.Error("the teardown ended without an error, want it retried")
	}
	if got := z.owners(); !reflect.DeepEqual(got, before) {
		t.Errorf("records %q, want %q", got, before)
	}
}

// A record set with the mark of another Organization, or with two marks, stays
// as it is, whatever its type, and DNSReady names its holder.
func TestTenantDNS_AnotherOrganizationsRecordStays(t *testing.T) {
	const wp = "wordpress.acme.omani.homes."
	ctx := context.Background()
	twoMarks := func(first, second string) string {
		return strings.Replace(luaSetOf(second, wp), `"comments":[`, `"comments":[{"content":"`+dnsitems.OwnerMark+`","account":"`+first+`"},`, 1)
	}
	for name, tc := range map[string]struct{ set, kind, holder string }{
		"an address record":         {aSetOf("beta", wp, "192.0.2.9"), "A", "beta"},
		"a failover record":         {luaSetOf("beta", wp), "LUA", "beta"},
		"two marks, its own first":  {twoMarks("acme", "beta"), "LUA", "acme and beta"},
		"two marks, its own second": {twoMarks("beta", "acme"), "LUA", "beta and acme"},
	} {
		for what, items := range map[string]client.Reader{"no item": claiming(), "claimed": claiming(wp), "released": releasing(nil, wp)} {
			t.Run(name+", "+what, func(t *testing.T) {
				z, r := newKeptZone(t, items, tc.set)
				before := z.sets[zoneKey(tc.kind, wp)]
				cond, err := r.tenantDNS(ctx, customerOrg())
				if err == nil || cond.Status != "False" || cond.Reason != dnsReasonNameHeld || !strings.Contains(cond.Message, "of Organization "+tc.holder+")") {
					t.Errorf("condition %+v, err %v; want False naming %s", cond, err, tc.holder)
				}
				if len(z.sets) != 6 {
					t.Errorf("records %q, want the five free names written beside it", z.owners())
				}
				if _, err := r.teardownTenantDNS(ctx, customerOrg()); err != nil {
					t.Fatal(err)
				}
				if got := z.sets[zoneKey(tc.kind, wp)]; len(z.sets) != 1 || !reflect.DeepEqual(got, before) {
					t.Errorf("records %q, want the one of %s as it was", z.owners(), tc.holder)
				}
			})
		}
	}
}

// A list that was deleted and made anew holds the item of the first Application
// that was reconciled since: no failover record is deleted for it, no address
// is written beside one, and the items that come back change nothing.
func TestTenantDNS_AListMadeAnewDeletesNothing(t *testing.T) {
	ctx := context.Background()
	const wp, shop, api = "wordpress.acme.omani.homes.", "shop.acme.omani.homes.", "api.acme.omani.homes."
	z, r := newKeptZone(t, claiming(wp, shop, api), luaSet(wp), luaSet(shop), luaSet(api))
	if cond, err := r.tenantDNS(ctx, customerOrg()); err != nil || cond.Status != "True" {
		t.Fatalf("condition %+v, err %v", cond, err)
	}
	before := z.owners()
	for _, step := range []struct {
		name  string
		items client.Reader
		ready bool
	}{
		{"no list", dnsItemsOf(nil), false},
		{"a new list without an item", claiming(), false},
		{"the first Application's item alone", claiming(api), false},
		{"another Organization's item alone", claiming("shop.other.omani.homes"), false},
		{"every item again", claiming(wp, shop, api), true},
	} {
		r.DNSItemsReader = step.items
		cond, err := r.tenantDNS(ctx, customerOrg())
		if (err == nil) != step.ready || (cond.Status == "True") != step.ready || !step.ready && (cond.Reason != dnsReasonFailoverHeld || !strings.Contains(cond.Message, wp)) {
			t.Errorf("%s: condition %+v, err %v", step.name, cond, err)
		}
		if got := z.owners(); !reflect.DeepEqual(got, before) {
			t.Fatalf("%s: records %q, want %q", step.name, got, before)
		}
	}
	// The list that held the items and no longer holds one says so.
	r.DNSItemsReader = releasing([]string{api}, wp, shop)
	if cond, err := r.tenantDNS(ctx, customerOrg()); err != nil || cond.Status != "True" {
		t.Errorf("condition %+v, err %v", cond, err)
	}
	if z.stands("LUA", wp) || z.stands("LUA", shop) || !z.stands("A", wp) || !z.stands("LUA", api) {
		t.Errorf("records %q, want the failover record of %s alone", z.owners(), api)
	}
}

// Values that end at any byte delete no record that has an item.
func TestTenantDNS_ValuesCutShortDeleteNothing(t *testing.T) {
	item := func(host string) dnsitems.Item {
		return dnsitems.Item{Hostname: host, Organization: "acme", Door: "console", Regions: []string{"a", "b"}, TTL: 60, ProbePort: 443}
	}
	raw, err := dnsitems.Render([]dnsitems.Item{item("a.acme.omani.homes"), item("shop.acme.omani.homes")}, []string{"wordpress.acme.omani.homes"})
	if err != nil {
		t.Fatal(err)
	}
	for i := range raw {
		z, r := newKeptZone(t, dnsItemsOf(map[string]string{dnsItemsKey: string(raw[:i])}), luaSet("a.acme.omani.homes."), luaSet("shop.acme.omani.homes."))
		_, _ = r.tenantDNS(context.Background(), customerOrg())
		if !z.stands("LUA", "a.acme.omani.homes") || !z.stands("LUA", "shop.acme.omani.homes") {
			t.Fatalf("a record that has an item was deleted for\n%s", raw[:i])
		}
	}
}

// A failover record that comes back after its item was released goes again.
func TestTenantDNS_AReleasedRecordThatComesBackGoesAgain(t *testing.T) {
	const wp = "wordpress.acme.omani.homes."
	z, r := newKeptZone(t, releasing(nil, wp), luaSet(wp))
	for range 2 {
		if _, err := r.tenantDNS(context.Background(), customerOrg()); err != nil || z.stands("LUA", wp) || !z.stands("A", wp) {
			t.Fatalf("records %q, err %v", z.owners(), err)
		}
		z.apply([]poolDNSRRSet{{Name: wp, Type: "A", ChangeType: "DELETE"}})
		z.add(t, luaSet(wp))
	}
}

// An Organization whose name is longer than the account of a comment has its six
// names, keeps them and takes them with it.
func TestTenantDNS_ALongNameHasItsNames(t *testing.T) {
	ctx := context.Background()
	org := customerOrg()
	org.Name = strings.Repeat("long-", 9) + "name"
	z, r := newKeptZone(t, claiming(), luaSetOf(dnsitems.Mark(org.Name), "shop.acme.omani.homes."))
	for range 2 {
		if cond, err := r.tenantDNS(ctx, org); err != nil || cond.Status != "True" || len(z.sets) != 7 {
			t.Fatalf("condition %+v, err %v, records %q", cond, err, z.owners())
		}
	}
	for _, set := range z.sets {
		if account := set.Comments[0].Account; len(account) > 40 || account != dnsitems.Mark(org.Name) {
			t.Errorf("%s has the account %q", set.Name, account)
		}
	}
	if _, err := r.teardownTenantDNS(ctx, org); err != nil || len(z.sets) != 0 {
		t.Errorf("err %v, records %q, want none", err, z.owners())
	}
}
