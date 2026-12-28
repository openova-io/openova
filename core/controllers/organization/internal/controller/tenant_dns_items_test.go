package controller

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	orgapi "github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
)

// failoverZone is a PowerDNS that holds rrsets in every zone and keeps what is
// PATCHed: "<changetype> <type> <name>" for each rrset.
type failoverZone struct {
	rrsets  string
	status  int
	gets    int
	patches [][]string
}

func (z *failoverZone) reconciler(t *testing.T, items client.Reader) *Reconciler {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-API-Key") != "k" {
			t.Errorf("%s without the key", r.Method)
		}
		if r.Method == http.MethodGet {
			z.gets++
			if z.status != 0 {
				w.WriteHeader(z.status)
				return
			}
			_, _ = w.Write([]byte(`{"name":"omani.homes.","rrsets":[` + z.rrsets + `]}`))
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var body struct {
			RRSets []poolDNSRRSet `json:"rrsets"`
		}
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Errorf("PATCH body: %v", err)
		}
		sent := []string{}
		for _, set := range body.RRSets {
			sent = append(sent, set.ChangeType+" "+set.Type+" "+set.Name)
		}
		z.patches = append(z.patches, sent)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	localSwitch(t, srv.URL, "k")
	return &Reconciler{Log: logr.Discard(), TenantConsoleLBIPv4: "198.51.100.7", DNSItemsReader: items}
}

// dnsItemsOf is a reader of the ConfigMap of the DNS items with data; nil data
// is a Sovereign without the ConfigMap.
func dnsItemsOf(data map[string]string) client.Reader {
	b := fake.NewClientBuilder()
	if data != nil {
		b = b.WithObjects(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: dnsItemsNamespace, Name: dnsItemsName}, Data: data})
	}
	return b.Build()
}

func claiming(hosts ...string) client.Reader {
	records := []string{}
	for _, h := range hosts {
		records = append(records, `{"hostname":"`+h+`","door":"console"}`)
	}
	return dnsItemsOf(map[string]string{dnsItemsKey: `{"geoFailover":{"records":[` + strings.Join(records, ",") + `]}}`})
}

func luaSet(name string) string {
	return `{"name":"` + name + `","type":"LUA","ttl":60,"records":[{"content":"A \"ifportup(443, {{'192.0.2.1'}, {'192.0.2.2'}})\"","disabled":false}]}`
}

func replaced(prefixes ...string) []string {
	out := []string{}
	for _, p := range prefixes {
		out = append(out, "REPLACE A "+p+".acme.omani.homes.")
	}
	return out
}

// A name has one writer: the Organization leaves out the name an item claims,
// removes its own old record once the engine's stands, and takes the name back
// when the item goes.
func TestTenantDNS_OneWriterPerName(t *testing.T) {
	const wp = "wordpress.acme.omani.homes"
	five := replaced("console", "*", "openclaw", "mail", "keycloak")
	six := replaced("console", "*", "wordpress", "openclaw", "mail", "keycloak")
	foreign := strings.Join([]string{
		luaSet("wordpress.other.omani.homes."),
		luaSet("wordpress.notacme.omani.homes."),
		`{"name":"x.acme.omani.homes.","type":"LUA","ttl":60,"records":[{"content":"A \"pickrandom({'192.0.2.1'})\"","disabled":false}]}`,
	}, ",")
	for name, tc := range map[string]struct {
		items   client.Reader
		rrsets  string
		want    []string
		gets    int
		message string
	}{
		"no items on the Sovereign":               {dnsItemsOf(nil), luaSet(wp + "."), six, 0, "6 names of acme.omani.homes written"},
		"claimed, the engine has not written yet": {claiming(wp), "", five, 1, "5 names of acme.omani.homes written"},
		"claimed, the engine's record stands": {claiming("WordPress.acme.omani.homes."), luaSet(wp + "."),
			append(append(append([]string{}, five[:2]...), "DELETE A "+wp+"."), five[2:]...), 1, "1 names follow their Application's Primary"},
		"the item went": {claiming("shop.other.omani.homes"), luaSet(wp + "."), append([]string{"DELETE LUA " + wp + "."}, six...), 1, "6 names of acme.omani.homes written"},
		"the item of a name of the wildcard went": {claiming(), luaSet("shop.acme.omani.homes."),
			append([]string{"DELETE LUA shop.acme.omani.homes."}, six...), 1, "6 names of acme.omani.homes written"},
		"other records stay": {claiming(), foreign, six, 1, "6 names of acme.omani.homes written"},
	} {
		t.Run(name, func(t *testing.T) {
			z := &failoverZone{rrsets: tc.rrsets}
			cond, err := z.reconciler(t, tc.items).tenantDNS(context.Background(), customerOrg())
			if err != nil || cond.Status != "True" || !strings.Contains(cond.Message, tc.message) {
				t.Fatalf("condition %+v, err %v; want True with %q", cond, err, tc.message)
			}
			if !reflect.DeepEqual(z.patches, [][]string{tc.want}) || z.gets != tc.gets {
				t.Fatalf("PATCHes %q after %d reads, want one of %q after %d", z.patches, z.gets, tc.want, tc.gets)
			}
		})
	}
}

// Whether a name is claimed must be known before it is written: an unreadable
// answer changes no record and is retried.
func TestTenantDNS_UnknownItemsWriteNothing(t *testing.T) {
	refused := interceptor.NewClient(fake.NewClientBuilder().Build(), interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return errors.New("refused")
		},
	})
	for name, tc := range map[string]struct {
		items  client.Reader
		status int
		reason string
	}{
		"the read fails":           {refused, 0, dnsReasonItemsUnknown},
		"the key is missing":       {dnsItemsOf(map[string]string{"other": "x"}), 0, dnsReasonItemsUnknown},
		"the values are no YAML":   {dnsItemsOf(map[string]string{dnsItemsKey: "geoFailover: ["}), 0, dnsReasonItemsUnknown},
		"an item names no host":    {claiming(""), 0, dnsReasonItemsUnknown},
		"the zone is not readable": {claiming("wordpress.acme.omani.homes"), http.StatusInternalServerError, dnsReasonPowerDNSError},
		"the zone is not served":   {claiming("wordpress.acme.omani.homes"), http.StatusNotFound, dnsReasonZoneNotServed},
	} {
		t.Run(name, func(t *testing.T) {
			z := &failoverZone{status: tc.status}
			r := z.reconciler(t, tc.items)
			cond, _ := r.tenantDNS(context.Background(), customerOrg())
			if cond.Status != "False" || cond.Reason != tc.reason {
				t.Errorf("condition %+v, want False with reason %s", cond, tc.reason)
			}
			if _, err := r.teardownTenantDNS(context.Background(), customerOrg()); err == nil {
				t.Error("the teardown ended without an error, want it retried")
			}
			if len(z.patches) != 0 {
				t.Errorf("PATCHed %q, want nothing written", z.patches)
			}
		})
	}
}

// The names of an Organization go with it, also the ones the engine wrote.
func TestTeardownTenantDNS_RemovesTheFailoverRecords(t *testing.T) {
	z := &failoverZone{rrsets: luaSet("wordpress.acme.omani.homes.") + "," + luaSet("wordpress.other.omani.homes.")}
	r := z.reconciler(t, claiming("wordpress.acme.omani.homes"))
	if _, err := r.teardownTenantDNS(context.Background(), customerOrg()); err != nil {
		t.Fatal(err)
	}
	want := []string{"DELETE LUA wordpress.acme.omani.homes."}
	for _, set := range replaced("console", "*", "wordpress", "openclaw", "mail", "keycloak") {
		want = append(want, strings.Replace(set, "REPLACE", "DELETE", 1))
	}
	if !reflect.DeepEqual(z.patches, [][]string{want}) {
		t.Fatalf("PATCHes %q, want %q", z.patches, want)
	}
}

// An Organization without a parent domain has no names of its own to write,
// but the engine's records below its label in the zone of the Sovereign go with
// their items, and all of them with the Organization.
func TestTenantDNS_ReleasesTheNamesOfAnOrganizationWithoutAParentDomain(t *testing.T) {
	const shop = "shop.acme.hw307.omani.works"
	const removed = "DELETE LUA " + shop + "."
	standing := strings.Join([]string{luaSet(shop + "."), luaSet("shop.other.hw307.omani.works."), luaSet("console.hw307.omani.works.")}, ",")
	org := func(sovereign string) *orgapi.Organization {
		o := customerOrg()
		o.Spec.TenantPublic.ParentDomain = ""
		o.Spec.SovereignRef = sovereign
		return o
	}
	const fqdn = "hw307.omani.works"
	for name, tc := range map[string]struct {
		org            *orgapi.Organization
		items          client.Reader
		status         int
		pass, teardown [][]string
		gets           int
		reason         string
	}{
		"the item went":            {org(fqdn), claiming("shop.other." + fqdn), 0, [][]string{{removed}}, [][]string{{removed}}, 1, ""},
		"the item stands":          {org(fqdn), claiming(shop), 0, nil, [][]string{{removed}}, 1, ""},
		"no items":                 {org(fqdn), dnsItemsOf(nil), 0, nil, nil, 0, ""},
		"no zone of a Sovereign":   {org("hw307"), claiming(), 0, nil, nil, 0, ""},
		"the zone is not served":   {org(fqdn), claiming(), http.StatusNotFound, nil, nil, 1, ""},
		"the items are unknown":    {org(fqdn), claiming(""), 0, nil, nil, 0, dnsReasonItemsUnknown},
		"the zone is not readable": {org(fqdn), claiming(), http.StatusInternalServerError, nil, nil, 1, dnsReasonPowerDNSError},
	} {
		t.Run(name, func(t *testing.T) {
			z := &failoverZone{rrsets: standing, status: tc.status}
			r := z.reconciler(t, tc.items)
			cond, err := r.tenantDNS(context.Background(), tc.org)
			wantStatus, wantReason := "Unknown", dnsReasonNotAttempted
			if tc.reason != "" {
				wantStatus, wantReason = "False", tc.reason
			}
			if cond.Status != wantStatus || cond.Reason != wantReason || (err != nil) != (tc.reason != "") {
				t.Errorf("condition %+v, err %v; want %s with reason %s", cond, err, wantStatus, wantReason)
			}
			if !reflect.DeepEqual(z.patches, tc.pass) || z.gets != tc.gets {
				t.Errorf("the pass PATCHed %q after %d reads, want %q after %d", z.patches, z.gets, tc.pass, tc.gets)
			}
			z.patches = nil
			if changed, err := r.teardownTenantDNS(context.Background(), tc.org); changed != (tc.teardown != nil) || (err != nil) != (tc.reason != "") {
				t.Errorf("teardown changed %v, err %v", changed, err)
			}
			if !reflect.DeepEqual(z.patches, tc.teardown) {
				t.Errorf("the teardown PATCHed %q, want %q", z.patches, tc.teardown)
			}
		})
	}
}

// An internal Organization has names of its own below its Sovereign, so its
// pass takes a name back when the item goes, as for any other.
func TestTenantDNS_AnInternalOrganizationTakesItsNameBack(t *testing.T) {
	const name = "shop.hw307-omani-works.hw307.omani.works."
	z := &failoverZone{rrsets: luaSet(name)}
	if _, err := z.reconciler(t, claiming()).tenantDNS(context.Background(), internalOrg()); err != nil {
		t.Fatal(err)
	}
	if len(z.patches) != 1 || z.patches[0][0] != "DELETE LUA "+name {
		t.Fatalf("PATCHes %q, want the stale record removed first", z.patches)
	}
}
