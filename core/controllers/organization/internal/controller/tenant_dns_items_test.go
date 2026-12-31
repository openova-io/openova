package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	orgapi "github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
	"github.com/openova-io/openova/core/controllers/pkg/dnsitems"
	"github.com/openova-io/openova/core/controllers/pkg/orgdns"
)

// failoverZone is a PowerDNS that holds rrsets in every zone and keeps what is
// PATCHed: "<changetype> <type> <name>" for each rrset.
type failoverZone struct {
	rrsets  string
	status  int
	gets    int
	patches [][]string
	sent    []poolDNSRRSet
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
		z.sent = append(z.sent, body.RRSets...)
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

func claiming(hosts ...string) client.Reader { return releasing(hosts) }

// releasing is a list with the items of claimed that names released as taken out.
func releasing(claimed []string, released ...string) client.Reader {
	records := []string{}
	for _, h := range claimed {
		records = append(records, `{"hostname":"`+h+`","door":"console"}`)
	}
	names, _ := json.Marshal(released)
	return dnsItemsOf(map[string]string{dnsItemsKey: fmt.Sprintf(`{"geoFailover":{"count":%d,"records":[%s],"released":%s}}`, len(records), strings.Join(records, ","), names)})
}

// luaSet is a record set the engine's hook wrote for the Organization acme.
func luaSet(name string) string { return luaSetOf("acme", name) }

// luaSetOf is one with the mark of org, or without a mark for "".
func luaSetOf(org, name string) string {
	return `{"name":"` + name + `","type":"LUA","ttl":60,"records":[{"content":"A \"ifportup(443, {{'192.0.2.1'}, {'192.0.2.2'}})\"","disabled":false}]` + markOf(org) + `}`
}

// aSetOf is an A record set as the step writes it, with the mark of org.
func aSetOf(org, name, address string) string {
	return `{"name":"` + name + `","type":"A","ttl":300,"records":[{"content":"` + address + `","disabled":false}]` + markOf(org) + `}`
}

func markOf(org string) string {
	if org == "" {
		return ""
	}
	return `,"comments":[{"content":"` + dnsitems.OwnerMark + `","account":"` + org + `","modified_at":1}]`
}

// sixSets are the A record sets of acme as the step wrote them, with the mark of org.
func sixSets(org string) string {
	out := []string{}
	for _, p := range orgdns.Prefixes {
		out = append(out, aSetOf(org, p+".acme.omani.homes.", "198.51.100.7"))
	}
	return strings.Join(out, ",")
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
		luaSetOf("other", "wordpress.other.omani.homes."),
		luaSetOf("notacme", "wordpress.notacme.omani.homes."),
		`{"name":"x.acme.omani.homes.","type":"LUA","ttl":60,"records":[{"content":"A \"pickrandom({'192.0.2.1'})\"","disabled":false}]}`,
	}, ",")
	for name, tc := range map[string]struct {
		items   client.Reader
		rrsets  string
		want    []string
		gets    int
		message string
	}{
		"no items on the Sovereign":               {dnsItemsOf(nil), "", six, 1, "6 names of acme.omani.homes written"},
		"claimed, the engine has not written yet": {claiming(wp), "", five, 1, "5 names of acme.omani.homes written"},
		"claimed, the engine's record stands": {claiming("WordPress.acme.omani.homes."), luaSet(wp+".") + "," + sixSets("acme"),
			append(append(append([]string{}, five[:2]...), "DELETE A "+wp+"."), five[2:]...), 1, "1 names follow their Application's Primary"},
		"the item went": {releasing([]string{"shop.other.omani.homes"}, wp), luaSet(wp + "."), append([]string{"DELETE LUA " + wp + "."}, six...), 1, "6 names of acme.omani.homes written"},
		"the item of a name of the wildcard went": {releasing(nil, "shop.acme.omani.homes"), luaSet("shop.acme.omani.homes."),
			append([]string{"DELETE LUA shop.acme.omani.homes."}, six...), 1, "6 names of acme.omani.homes written"},
		"a name of the wildcard without an item stays": {claiming(), luaSet("shop.acme.omani.homes."), six, 1, "shop.acme.omani.homes. LUA (this Organization's, its item was not released)"},
		"released and claimed again":                   {releasing([]string{wp}, wp), luaSet(wp + "."), five, 1, "5 names of acme.omani.homes written"},
		"other records stay":                           {claiming(), foreign, six, 1, "6 names of acme.omani.homes written"},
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
			for _, set := range z.sent {
				if set.ChangeType == "REPLACE" && !reflect.DeepEqual(set.Comments, []poolDNSComment{{Content: dnsitems.OwnerMark, Account: "acme"}}) {
					t.Errorf("%s written with the comments %v, want the mark of acme", set.Name, set.Comments)
				}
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
		"the read fails":                 {refused, 0, dnsReasonItemsUnknown},
		"the key is missing":             {dnsItemsOf(map[string]string{"other": "x"}), 0, dnsReasonItemsUnknown},
		"the values are no YAML":         {dnsItemsOf(map[string]string{dnsItemsKey: "geoFailover: ["}), 0, dnsReasonItemsUnknown},
		"an item names no host":          {claiming(""), 0, dnsReasonItemsUnknown},
		"the value is empty":             {dnsItemsOf(map[string]string{dnsItemsKey: ""}), 0, dnsReasonItemsUnknown},
		"the value is null":              {dnsItemsOf(map[string]string{dnsItemsKey: "null"}), 0, dnsReasonItemsUnknown},
		"the value holds nothing":        {dnsItemsOf(map[string]string{dnsItemsKey: "{}"}), 0, dnsReasonItemsUnknown},
		"the list is missing":            {dnsItemsOf(map[string]string{dnsItemsKey: "geoFailover: {}"}), 0, dnsReasonItemsUnknown},
		"the list is null":               {dnsItemsOf(map[string]string{dnsItemsKey: "geoFailover: {count: 0, records: null}"}), 0, dnsReasonItemsUnknown},
		"the list is cut short":          {dnsItemsOf(map[string]string{dnsItemsKey: "geoFailover: {count: 1, records: []}"}), 0, dnsReasonItemsUnknown},
		"empty without saying so":        {dnsItemsOf(map[string]string{dnsItemsKey: "geoFailover: {records: []}"}), 0, dnsReasonItemsUnknown},
		"the zone is not readable":       {claiming("wordpress.acme.omani.homes"), http.StatusInternalServerError, dnsReasonPowerDNSError},
		"the released names are no list": {dnsItemsOf(map[string]string{dnsItemsKey: "geoFailover: {count: 0, records: [], released: x}"}), 0, dnsReasonItemsUnknown},
		"the zone is not served":         {claiming("wordpress.acme.omani.homes"), http.StatusNotFound, dnsReasonZoneNotServed},
	} {
		t.Run(name, func(t *testing.T) {
			z := &failoverZone{status: tc.status, rrsets: luaSet("shop.acme.omani.homes.") + "," + sixSets("acme")}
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
	z := &failoverZone{rrsets: luaSet("wordpress.acme.omani.homes.") + "," + luaSetOf("other", "wordpress.other.omani.homes.") + "," + sixSets("acme")}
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
	const fqdn = "s1.cloud.example"
	const shop = "shop.acme." + fqdn
	const removed = "DELETE LUA " + shop + "."
	standing := strings.Join([]string{luaSet(shop + "."), luaSet("shop.other." + fqdn + "."), luaSet("console." + fqdn + ".")}, ",")
	org := func(sovereign string) *orgapi.Organization {
		o := customerOrg()
		o.Spec.TenantPublic.ParentDomain = ""
		o.Spec.SovereignRef = sovereign
		return o
	}
	for name, tc := range map[string]struct {
		org            *orgapi.Organization
		items          client.Reader
		status         int
		pass, teardown [][]string
		gets           int
		reason         string
	}{
		"the item went":            {org(fqdn), releasing([]string{"shop.other." + fqdn}, shop), 0, [][]string{{removed}}, [][]string{{removed}}, 1, ""},
		"the item stands":          {org(fqdn), claiming(shop), 0, nil, [][]string{{removed}}, 1, ""},
		"a list made anew":         {org(fqdn), claiming(), 0, nil, [][]string{{removed}}, 1, ""},
		"no items":                 {org(fqdn), dnsItemsOf(nil), 0, nil, nil, 0, ""},
		"no zone of a Sovereign":   {org("s1"), claiming(), 0, nil, nil, 0, ""},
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
	org := internalOrg()
	name := "shop." + org.Spec.Slug + "." + org.Spec.SovereignRef + "."
	z := &failoverZone{rrsets: luaSetOf(org.Name, name)}
	if _, err := z.reconciler(t, releasing(nil, name)).tenantDNS(context.Background(), org); err != nil {
		t.Fatal(err)
	}
	if len(z.patches) != 1 || z.patches[0][0] != "DELETE LUA "+name {
		t.Fatalf("PATCHes %q, want the stale record removed first", z.patches)
	}
}

// A record set is deleted only when it is this Organization's: its mark names
// it, or it has none and equals what the step writes. Also of the names the items
// release every other one below its
// domain stays, by a pass, by the teardown and by the pass of an Organization
// without a parent domain, and is named for a person when it has no mark.
func TestTenantDNS_DeletesOnlyTheOrganizationsOwnRecords(t *testing.T) {
	hand := `{"name":"files.acme.omani.homes.","type":"LUA","ttl":60,"records":[{"content":"A \"ifportup(8443, {'203.0.113.5'})\""}]`
	for name, tc := range map[string]struct {
		rrsets string
		named  string // what DNSReady says of it, "" for nothing
	}{
		"a label with the same beginning":                         {luaSetOf("acme-dev", "shop.acme-dev.omani.homes."), ""},
		"an A record written by hand":                             {aSetOf("", "shop.acme.omani.homes.", "192.0.2.9"), ""},
		"the records of the zone itself":                          {`{"name":"omani.homes.","type":"SOA","records":[{"content":"x"}]},` + luaSetOf("", "omani.homes.") + "," + luaSetOf("", "*.omani.homes.") + "," + luaSetOf("", "console.omani.homes."), ""},
		"the Organization's own domain":                           {luaSetOf("", "acme.omani.homes."), ""},
		"a failover record without mark":                          {hand + `}`, "files.acme.omani.homes. LUA (no owner's mark)"},
		"a comment that is not the mark":                          {hand + `,"comments":[{"content":"mine","account":"acme"}]}`, "files.acme.omani.homes. LUA (no owner's mark)"},
		"the AAAA form without mark":                              {`{"name":"six.acme.omani.homes.","type":"LUA","ttl":60,"records":[{"content":"AAAA \"ifportup(443, {'2001:db8::1'})\""}]}`, "six.acme.omani.homes."},
		"the record of an Organization whose label ends the same": {luaSetOf("dev.acme", "shop.dev.acme.omani.homes."), ""},
	} {
		t.Run(name, func(t *testing.T) {
			z := &failoverZone{rrsets: tc.rrsets}
			r := z.reconciler(t, releasing([]string{"shop.other.omani.homes"}, "files.acme.omani.homes", "six.acme.omani.homes", "shop.acme.omani.homes", "acme.omani.homes", "omani.homes"))
			cond, err := r.tenantDNS(context.Background(), customerOrg())
			if err != nil || cond.Status != "True" || !strings.Contains(cond.Message, tc.named) || strings.Contains(cond.Message, "delete them by hand") != (tc.named != "") {
				t.Errorf("condition %+v, err %v; want True naming %q", cond, err, tc.named)
			}
			if _, err := r.teardownTenantDNS(context.Background(), customerOrg()); err != nil {
				t.Errorf("teardown: %v", err)
			}
			for _, set := range z.sent {
				if set.ChangeType == "DELETE" {
					t.Errorf("deleted %s %s", set.Type, set.Name)
				}
			}
		})
	}
	t.Run("without a parent domain", func(t *testing.T) {
		org := customerOrg()
		org.Spec.TenantPublic.ParentDomain, org.Spec.SovereignRef = "", "omani.homes"
		z := &failoverZone{rrsets: hand + `}`}
		r := z.reconciler(t, claiming())
		cond, err := r.tenantDNS(context.Background(), org)
		if err != nil || !strings.Contains(cond.Message, "files.acme.omani.homes. LUA (no owner's mark)") {
			t.Errorf("condition %+v, err %v; want the record named", cond, err)
		}
		if changed, err := r.teardownTenantDNS(context.Background(), org); changed || err != nil || len(z.patches) != 0 {
			t.Errorf("teardown changed %v, %v; PATCHes %q, want none", changed, err, z.patches)
		}
	})
}

// At a name the step writes itself: whose A-record goes beside the engine's
// record and with the Organization, and what is written where a failover record
// stands that is not the Organization's.
func TestTenantDNS_TheOwnerOfItsOwnNames(t *testing.T) {
	const wp = "wordpress.acme.omani.homes."
	const drop = "DELETE A " + wp
	for name, tc := range map[string]struct {
		a       string
		deleted bool
	}{
		"its own mark, another address":                 {aSetOf("acme", wp, "192.0.2.77"), true},
		"no mark and what the step writes":              {aSetOf("", wp, "198.51.100.7"), true},
		"no mark and another address":                   {aSetOf("", wp, "192.0.2.77"), false},
		"no mark, the address and another one":          {`{"name":"` + wp + `","type":"A","ttl":300,"records":[{"content":"198.51.100.7"},{"content":"192.0.2.77"}]}`, false},
		"no mark, the address and another time to live": {`{"name":"` + wp + `","type":"A","ttl":60,"records":[{"content":"198.51.100.7"}]}`, false},
	} {
		t.Run(name, func(t *testing.T) {
			z := &failoverZone{rrsets: luaSet(wp) + "," + tc.a}
			r := z.reconciler(t, claiming(wp))
			cond, err := r.tenantDNS(context.Background(), customerOrg())
			if err != nil || cond.Status != "True" {
				t.Fatalf("condition %+v, err %v", cond, err)
			}
			if got := slices.Contains(z.patches[0], drop); got != tc.deleted || strings.Contains(cond.Message, wp+" A (") == tc.deleted {
				t.Errorf("PATCHes %q, condition %q; want deleted %v, else named", z.patches, cond.Message, tc.deleted)
			}
			z.patches = nil
			if _, err := r.teardownTenantDNS(context.Background(), customerOrg()); err != nil {
				t.Fatal(err)
			}
			if got := slices.Contains(z.patches[0], drop); got != tc.deleted || !slices.Contains(z.patches[0], "DELETE LUA "+wp) {
				t.Errorf("the teardown PATCHed %q, want the engine's record and deleted %v", z.patches, tc.deleted)
			}
		})
	}
	for name, owner := range map[string]string{"no mark": "", "another Organization": "other", "its own mark and not released": "acme"} {
		t.Run("a failover record nobody claims, "+name, func(t *testing.T) {
			z := &failoverZone{rrsets: luaSetOf(owner, wp)}
			cond, err := z.reconciler(t, claiming()).tenantDNS(context.Background(), customerOrg())
			reason := dnsReasonFailoverHeld
			if owner == "other" {
				reason = dnsReasonNameHeld
			}
			if err == nil || cond.Status != "False" || cond.Reason != reason || !strings.Contains(cond.Message, "5 names of acme.omani.homes written") || !strings.Contains(cond.Message, wp+" LUA (") {
				t.Errorf("condition %+v, err %v; want False with %s, 5 names written and the record named", cond, err, reason)
			}
			if want := replaced("console", "*", "openclaw", "mail", "keycloak"); !reflect.DeepEqual(z.patches, [][]string{want}) {
				t.Errorf("PATCHes %q, want %q", z.patches, want)
			}
		})
	}
}

// An answer that is not the whole zone writes and deletes nothing, and the key of the
// PowerDNS stands in no message.
func TestTenantDNS_APartOfTheZoneChangesNothing(t *testing.T) {
	for name, body := range map[string]string{
		"an empty object": "{}", "no record sets": `{"rrsets":null}`, "an empty body": "",
		"cut short": `{"rrsets":[` + luaSet("shop.acme.omani.homes."),
	} {
		t.Run(name, func(t *testing.T) {
			sent := ""
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					_, _ = io.WriteString(w, body)
					return
				}
				raw, _ := io.ReadAll(r.Body)
				sent += string(raw)
				w.WriteHeader(http.StatusNoContent)
			}))
			defer srv.Close()
			localSwitch(t, srv.URL, "k-only-in-the-header")
			r := &Reconciler{Log: logr.Discard(), TenantConsoleLBIPv4: "198.51.100.7", DNSItemsReader: claiming()}
			cond, err := r.tenantDNS(context.Background(), customerOrg())
			_, derr := r.teardownTenantDNS(context.Background(), customerOrg())
			if sent != "" || cond.Status != "False" || cond.Reason != dnsReasonPowerDNSError || derr == nil {
				t.Errorf("sent %q, condition %+v, teardown %v; want nothing sent and both retried", sent, cond, derr)
			}
			if strings.Contains(fmt.Sprint(cond, err, derr), "k-only-in-the-header") {
				t.Error("the key stands in a message")
			}
		})
	}
}

// A label is one DNS label: with a dot the names would lie below the domain of
// another Organization, so nothing is written or deleted and DNSReady says why.
func TestTenantDNS_ALabelWithADotIsRefused(t *testing.T) {
	for _, parent := range []string{"omani.homes", ""} {
		org := customerOrg()
		org.Spec.TenantPublic.ParentDomain, org.Spec.TenantPublic.Subdomain = parent, "dev.acme"
		z := &failoverZone{rrsets: luaSet("shop.dev.acme.omani.homes.")}
		r := z.reconciler(t, claiming())
		cond, err := r.tenantDNS(context.Background(), org)
		if err != nil || cond.Status != "False" || cond.Reason != dnsReasonLabel || !strings.Contains(cond.Message, `"dev.acme" holds a dot`) {
			t.Errorf("condition %+v, err %v; want False with %s", cond, err, dnsReasonLabel)
		}
		if changed, err := r.teardownTenantDNS(context.Background(), org); changed || err != nil {
			t.Errorf("teardown changed %v, %v", changed, err)
		}
		if len(z.patches) != 0 {
			t.Errorf("PATCHed %q", z.patches)
		}
	}
}
