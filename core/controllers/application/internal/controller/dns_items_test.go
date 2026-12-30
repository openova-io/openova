package controller

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/endpoints"
	"github.com/openova-io/openova/core/controllers/pkg/regionfile"
	"github.com/openova-io/openova/core/controllers/pkg/regions"
)

const dnsTestFQDN = "hw307.omani.works"

func eps(hosts ...string) []endpoints.Endpoint {
	out := make([]endpoints.Endpoint, 0, len(hosts))
	for _, h := range hosts {
		out = append(out, endpoints.Endpoint{Name: "web", Hostname: h, Port: 443, TLS: true})
	}
	return out
}

// TestAppDNSItems: ADR-0027 R9 — one item per name of an Application
// placed in two or more regions, the Primary first, ttl 60, probePort 443,
// and only for the names below the Organization's own public domain.
func TestAppDNSItems(t *testing.T) {
	cases := []struct {
		name    string
		eps     []endpoints.Endpoint
		primary string
		placed  []string
		want    []dnsItem
	}{
		{"primary first", eps("wp.acme.omani.homes"), "b", []string{"a", "b", "c"},
			[]dnsItem{{Hostname: "wp.acme.omani.homes", Door: "console", Regions: []string{"b", "a", "c"}, TTL: 60, ProbePort: 443}}},
		{"primary already first", eps("wp.acme.omani.homes"), "a", []string{"a", "b"},
			[]dnsItem{{Hostname: "wp.acme.omani.homes", Door: "console", Regions: []string{"a", "b"}, TTL: 60, ProbePort: 443}}},
		{"primary not placed keeps the placement order", eps("wp.acme.omani.homes"), "z", []string{"a", "b"},
			[]dnsItem{{Hostname: "wp.acme.omani.homes", Door: "console", Regions: []string{"a", "b"}, TTL: 60, ProbePort: 443}}},
		{"one region has no item", eps("wp.acme.omani.homes"), "a", []string{"a"}, nil},
		{"a repeated region counts once", eps("wp.acme.omani.homes"), "a", []string{"a", "a"}, nil},
		{"no endpoints", nil, "a", []string{"a", "b"}, []dnsItem{}},
		{"names normalised, repeated and invalid dropped, sorted", eps("WP.acme.omani.homes.", "wp.acme.omani.homes", "localhost", "bad_name.omani.homes", "", "api.acme.omani.homes"), "b", []string{"a", "b"},
			[]dnsItem{
				{Hostname: "api.acme.omani.homes", Door: "console", Regions: []string{"b", "a"}, TTL: 60, ProbePort: 443},
				{Hostname: "wp.acme.omani.homes", Door: "console", Regions: []string{"b", "a"}, TTL: 60, ProbePort: 443},
			}},
		{"only names below the Organization's domain", eps("auth."+dnsTestFQDN, "wp.other.omani.homes", "wp.notacme.omani.homes", "acme.omani.homes", "wp.acme.omani.homes.example.org", "wp.acme.omani.homes"), "a", []string{"a", "b"},
			[]dnsItem{{Hostname: "wp.acme.omani.homes", Door: "console", Regions: []string{"a", "b"}, TTL: 60, ProbePort: 443}}},
		{"a name of the Sovereign has none", eps("auth." + dnsTestFQDN), "a", []string{"a", "b"}, []dnsItem{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := appDNSItems(tc.eps, "acme.omani.homes", tc.primary, tc.placed)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("appDNSItems = %#v, want %#v", got, tc.want)
			}
		})
	}
	t.Run("an Organization without a public domain has none", func(t *testing.T) {
		if got := appDNSItems(eps("wp.acme."+dnsTestFQDN, "wp.acme.omani.homes"), "", "a", []string{"a", "b"}); len(got) != 0 {
			t.Fatalf("appDNSItems = %#v, want none", got)
		}
	})
}

// TestOrgPublicDomain: the domain is the one the Organization's own record
// sets and its console listener have, never one that holds the Sovereign's
// own names.
func TestOrgPublicDomain(t *testing.T) {
	label, parent, _ := strings.Cut(dnsTestFQDN, ".")
	type spec = map[string]interface{}
	for _, tc := range []struct {
		name string
		spec spec
		want string
	}{
		{"the parent domain", spec{"slug": "acme", "kind": "customer", "sovereignRef": dnsTestFQDN, "tenantPublic": spec{"parentDomain": "omani.homes"}}, "acme.omani.homes"},
		{"its subdomain", spec{"slug": "acme", "kind": "customer", "sovereignRef": dnsTestFQDN, "tenantPublic": spec{"parentDomain": "Omani.Homes.", "subdomain": "WWW"}}, "www.omani.homes"},
		{"a label with a dot, below another Organization", spec{"slug": "acme", "kind": "customer", "sovereignRef": dnsTestFQDN, "tenantPublic": spec{"parentDomain": "omani.homes", "subdomain": "dev.acme"}}, ""},
		{"an internal Organization below the Sovereign", spec{"slug": "openova", "kind": "internal", "sovereignRef": dnsTestFQDN}, "openova." + dnsTestFQDN},
		{"a customer without a parent domain", spec{"slug": "acme", "kind": "customer", "sovereignRef": dnsTestFQDN}, ""},
		{"a domain that is the Sovereign's", spec{"slug": "acme", "kind": "customer", "tenantPublic": spec{"parentDomain": parent, "subdomain": label}}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := orgPublicDomain(&unstructured.Unstructured{Object: spec{"spec": tc.spec}}, dnsTestFQDN); got != tc.want {
				t.Fatalf("orgPublicDomain = %q, want %q", got, tc.want)
			}
		})
	}
	if got := orgPublicDomain(nil, dnsTestFQDN); got != "" {
		t.Fatalf("no Organization: %q, want none", got)
	}
}

func TestMergeDNSItems(t *testing.T) {
	item := func(h string, regs ...string) dnsItem {
		return dnsItem{Hostname: h, Regions: regs, TTL: 60, ProbePort: 443}
	}
	cur := []ownedItem{
		{item: item("a.omani.homes", "x", "y"), owner: "org-acme/a"},
		{item: item("b.omani.homes", "x", "y"), owner: "org-acme/b"},
	}
	cases := []struct {
		name  string
		owner string
		want  []dnsItem
		out   []ownedItem
	}{
		{"replace the owner's items", "org-acme/a", []dnsItem{item("a.omani.homes", "y", "x")}, []ownedItem{
			{item: item("a.omani.homes", "y", "x"), owner: "org-acme/a"},
			{item: item("b.omani.homes", "x", "y"), owner: "org-acme/b"},
		}},
		{"remove the owner's items", "org-acme/a", nil, []ownedItem{
			{item: item("b.omani.homes", "x", "y"), owner: "org-acme/b"},
		}},
		{"a name another Application holds stays with it", "org-other/c", []dnsItem{item("b.omani.homes", "y", "x"), item("c.omani.homes", "y", "x")}, []ownedItem{
			{item: item("a.omani.homes", "x", "y"), owner: "org-acme/a"},
			{item: item("b.omani.homes", "x", "y"), owner: "org-acme/b"},
			{item: item("c.omani.homes", "y", "x"), owner: "org-other/c"},
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := mergeDNSItems(cur, tc.owner, tc.want)
			if !reflect.DeepEqual(got, tc.out) {
				t.Fatalf("mergeDNSItems = %#v, want %#v", got, tc.out)
			}
		})
	}
}

// TestRenderDNSItems: the file is the ConfigMap kit slot 11 reads, its
// values the exact geoFailover.records shape, and it parses back.
func TestRenderDNSItems(t *testing.T) {
	in := []ownedItem{
		{item: dnsItem{Hostname: "wp.acme.omani.homes", Door: "console", Regions: []string{"b", "a"}, TTL: 60, ProbePort: 443}, owner: "org-acme/wp"},
		{item: dnsItem{Hostname: "api.acme.omani.homes", Organization: "acme", Door: "console", Regions: []string{"a", "b"}, TTL: 60, ProbePort: 443}, owner: "org-acme/api"},
	}
	data, err := renderDNSItems(in, []string{"old.acme.omani.homes"})
	if err != nil {
		t.Fatal(err)
	}
	var doc dnsItemsConfigMapDoc
	if err := yaml.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Kind != "ConfigMap" || doc.Metadata.Name != "powerdns-dns-items" || doc.Metadata.Namespace != "flux-system" || doc.Metadata.Labels["reconcile.fluxcd.io/watch"] != "Enabled" {
		t.Fatalf("not the ConfigMap kit slot 11 reads: %s", data)
	}
	var values map[string]interface{}
	if err := yaml.Unmarshal([]byte(doc.Data["values.yaml"]), &values); err != nil {
		t.Fatal(err)
	}
	wantValues := map[string]interface{}{"geoFailover": map[string]interface{}{"count": float64(2), "records": []interface{}{
		map[string]interface{}{"hostname": "api.acme.omani.homes", "organization": "acme", "door": "console", "regions": []interface{}{"a", "b"}, "ttl": float64(60), "probePort": float64(443)},
		map[string]interface{}{"hostname": "wp.acme.omani.homes", "door": "console", "regions": []interface{}{"b", "a"}, "ttl": float64(60), "probePort": float64(443)},
	}, "released": []interface{}{"old.acme.omani.homes"}}}
	if !reflect.DeepEqual(values, wantValues) {
		t.Fatalf("values = %#v, want %#v", values, wantValues)
	}
	back, released, err := parseDNSItems(data)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(back, []ownedItem{in[1], in[0]}) || !reflect.DeepEqual(released, []string{"old.acme.omani.homes"}) {
		t.Fatalf("parse(render) = %#v, released %q", back, released)
	}
	empty, err := renderDNSItems(nil, nil)
	if err != nil || !strings.Contains(string(empty), "count: 0\n      records: []") {
		t.Fatalf("an empty file must still carry an empty list and its count: %s %v", empty, err)
	}
	if _, _, err := parseDNSItems([]byte("kind: Secret\nmetadata:\n  name: x\n")); err == nil {
		t.Fatal("a file that is not the ConfigMap must not parse")
	}
}

func newDNSReconciler(t *testing.T, fg *fakeGitea) *Reconciler {
	t.Helper()
	fg.orgsExist["openova"] = true
	r := newReconciler(t, fg)
	r.Cfg.SovereignFQDN = dnsTestFQDN
	return r
}

func dnsFile(t *testing.T, fg *fakeGitea) []ownedItem {
	t.Helper()
	items, _ := dnsFileOf(t, fg)
	return items
}

// dnsFileOf reads the items of the file and the released hostnames.
func dnsFileOf(t *testing.T, fg *fakeGitea) ([]ownedItem, []string) {
	t.Helper()
	data, ok := fg.get("openova", "sovereign-regions", "main", dnsItemsPath(dnsTestFQDN))
	if !ok {
		t.Fatal("no file of DNS items")
	}
	items, released, err := parseDNSItems(data)
	if err != nil {
		t.Fatal(err)
	}
	return items, released
}

// TestSyncDNSItems: one commit per change, none when unchanged, the file
// made when missing, removal on delete, a lost compare-and-swap requeues.
func TestSyncDNSItems(t *testing.T) {
	ctx := context.Background()
	wp := []dnsItem{{Hostname: "wp.acme.omani.homes", Door: "console", Regions: []string{testRegionB, testRegionA}, TTL: 60, ProbePort: 443}}
	apiItem := []dnsItem{{Hostname: "api.acme.omani.homes", Door: "console", Regions: []string{testRegionA, testRegionB}, TTL: 60, ProbePort: 443}}

	t.Run("ensure makes an empty file once", func(t *testing.T) {
		fg := newFakeGitea()
		r := newDNSReconciler(t, fg)
		for i := 0; i < 2; i++ {
			if err := r.syncDNSItems(ctx, "", nil, true); err != nil {
				t.Fatal(err)
			}
		}
		if len(fg.commits) != 1 || len(dnsFile(t, fg)) != 0 {
			t.Fatalf("commits = %d, want 1 empty file", len(fg.commits))
		}
		if got := fg.commits[0].Files[0].Path; got != "clusters/hw307.omani.works/continuum/dns-items/dns-items.yaml" {
			t.Fatalf("path = %s", got)
		}
	})
	t.Run("nothing to remove writes nothing", func(t *testing.T) {
		fg := newFakeGitea()
		r := newDNSReconciler(t, fg)
		if err := r.syncDNSItems(ctx, "org-acme/wp", nil, false); err != nil || len(fg.commits) != 0 {
			t.Fatalf("err %v commits %d", err, len(fg.commits))
		}
	})
	t.Run("add, keep, move, remove", func(t *testing.T) {
		fg := newFakeGitea()
		r := newDNSReconciler(t, fg)
		if err := r.syncDNSItems(ctx, "org-acme/wp", wp, true); err != nil {
			t.Fatal(err)
		}
		if got := dnsFile(t, fg); len(got) != 1 || got[0].owner != "org-acme/wp" || got[0].item.Regions[0] != testRegionB {
			t.Fatalf("items = %#v", got)
		}
		if err := r.syncDNSItems(ctx, "org-acme/wp", wp, true); err != nil || len(fg.commits) != 1 {
			t.Fatalf("an unchanged item committed again: err %v commits %d", err, len(fg.commits))
		}
		moved := []dnsItem{{Hostname: "wp.acme.omani.homes", Door: "console", Regions: []string{testRegionA, testRegionB}, TTL: 60, ProbePort: 443}}
		if err := r.syncDNSItems(ctx, "org-acme/wp", moved, true); err != nil {
			t.Fatal(err)
		}
		if got := dnsFile(t, fg); got[0].item.Regions[0] != testRegionA || len(fg.commits) != 2 {
			t.Fatalf("the Primary did not move: %#v", got)
		}
		if err := r.syncDNSItems(ctx, "org-acme/wp", nil, false); err != nil {
			t.Fatal(err)
		}
		if got, released := dnsFileOf(t, fg); len(got) != 0 || len(fg.commits) != 3 || !reflect.DeepEqual(released, []string{"wp.acme.omani.homes"}) {
			t.Fatalf("delete left %#v, released %q", got, released)
		}
		// Another Application's change keeps what was released, the same name
		// with an item again is not released any more.
		if err := r.syncDNSItems(ctx, "org-acme/api", apiItem, true); err != nil {
			t.Fatal(err)
		}
		if _, released := dnsFileOf(t, fg); !reflect.DeepEqual(released, []string{"wp.acme.omani.homes"}) {
			t.Fatalf("released %q, want wp still", released)
		}
		if err := r.syncDNSItems(ctx, "org-acme/wp", wp, true); err != nil {
			t.Fatal(err)
		}
		if got, released := dnsFileOf(t, fg); len(got) != 2 || len(released) != 0 {
			t.Fatalf("items %#v, released %q, want two and none", got, released)
		}
	})
	// A file that was made anew holds what was written since, and nothing in it
	// says that the record of any other name may go.
	t.Run("a file that was deleted is made anew and releases nothing", func(t *testing.T) {
		for _, first := range []string{"org-acme/api", "org-acme/gone"} {
			before := newFakeGitea()
			r := newDNSReconciler(t, before)
			for owner, want := range map[string][]dnsItem{"org-acme/wp": wp, "org-acme/api": apiItem} {
				if err := r.syncDNSItems(ctx, owner, want, true); err != nil {
					t.Fatal(err)
				}
			}
			fg := newFakeGitea()
			r = newDNSReconciler(t, fg)
			want := apiItem
			if first == "org-acme/gone" {
				want = nil
			}
			if err := r.syncDNSItems(ctx, first, want, true); err != nil {
				t.Fatal(err)
			}
			if got, released := dnsFileOf(t, fg); len(got) != len(want) || len(released) != 0 {
				t.Fatalf("items %#v, released %q, want only the ones of %s and none released", got, released, first)
			}
		}
	})
	t.Run("another writer first requeues", func(t *testing.T) {
		fg := newFakeGitea()
		r := newDNSReconciler(t, fg)
		fg.beforeCommit = func() {
			_, _, _ = fg.PutFile(ctx, "openova", "sovereign-regions", "main", dnsItemsPath(dnsTestFQDN), []byte("other"), "")
		}
		if err := r.syncDNSItems(ctx, "org-acme/wp", wp, true); !errors.Is(err, errRegionFileMoved) {
			t.Fatalf("err = %v, want errRegionFileMoved", err)
		}
	})
	// The items of every Application lie in one file: a file that is not
	// readable is kept byte for byte, by a write, by a removal, by the pass of a
	// platform Application and by the question which names it holds.
	other := []ownedItem{
		{owner: "org-other/shop", item: dnsItem{Hostname: "shop.other.omani.homes", Regions: []string{testRegionA, testRegionB}, TTL: 60, ProbePort: 443}},
		{owner: "org-other/web", item: dnsItem{Hostname: "web.other.omani.homes", Regions: []string{testRegionA, testRegionB}, TTL: 60, ProbePort: 443}},
	}
	whole, err := renderDNSItems(other, nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, file := range map[string]string{
		"not YAML":                  ": not yaml [",
		"a merge left its marks":    "<<<<<<< ours\n" + string(whole),
		"another object":            strings.Replace(string(whole), "powerdns-dns-items", "other", 1),
		"no list of items":          strings.Replace(string(whole), "records:", "recordz:", 1),
		"fewer items than it says":  strings.Replace(string(whole), "count: 2", "count: 3", 1),
		"items and no owner at all": strings.Replace(string(whole), "applications.yaml", "gone.yaml", 1),
		"one item without an owner": strings.Replace(string(whole), "    web.other.omani.homes: org-other/web\n", "", 1),
		"an owner without an item":  strings.Replace(string(whole), "    web.other.omani.homes: org-other/web\n", "    web.other.omani.homes: org-other/web\n    x.other.omani.homes: org-other/x\n", 1),
		"one host twice":            strings.Replace(string(whole), "hostname: web.other", "hostname: shop.other", 1),
		"a host that is none":       strings.Replace(string(whole), "hostname: web.other.omani.homes", "hostname: Web", 1),
	} {
		t.Run("a file that is not readable is kept: "+name, func(t *testing.T) {
			if file == string(whole) {
				t.Fatal("the case changes nothing")
			}
			fg := newFakeGitea()
			r := newDNSReconciler(t, fg)
			_, _, _ = fg.PutFile(ctx, "openova", "sovereign-regions", "main", dnsItemsPath(dnsTestFQDN), []byte(file), "")
			_, held := r.standingDNSItems(ctx)
			for what, err := range map[string]error{
				"add":    r.syncDNSItems(ctx, "org-acme/wp", wp, true),
				"remove": r.syncDNSItems(ctx, "org-acme/wp", nil, false),
				"ensure": r.syncDNSItems(ctx, "", nil, true),
				"read":   held,
			} {
				if err == nil || !strings.HasSuffix(err.Error(), "restore it from its history") {
					t.Errorf("%s: %v, want an error that says what a person does", what, err)
				}
			}
			if len(fg.commits) != 0 {
				t.Errorf("%d commits over the file", len(fg.commits))
			}
		})
	}
	t.Run("a file written before the count existed keeps its items and gets the count", func(t *testing.T) {
		fg := newFakeGitea()
		r := newDNSReconciler(t, fg)
		_, _, _ = fg.PutFile(ctx, "openova", "sovereign-regions", "main", dnsItemsPath(dnsTestFQDN), []byte(strings.Replace(string(whole), "      count: 2\n", "", 1)), "")
		if err := r.syncDNSItems(ctx, "", nil, true); err != nil || len(fg.commits) != 1 {
			t.Fatalf("err %v, %d commits, want one", err, len(fg.commits))
		}
		if got := string(fg.commits[0].Files[0].Content); got != string(whole) {
			t.Fatalf("written:\n%s\nwant:\n%s", got, whole)
		}
	})
	t.Run("no fleet: no FQDN or one region", func(t *testing.T) {
		fg := newFakeGitea()
		r := newDNSReconciler(t, fg)
		r.Cfg.SovereignFQDN = ""
		if err := r.syncDNSItems(ctx, "org-acme/wp", wp, true); err != nil || len(fg.commits) != 0 {
			t.Fatalf("err %v commits %d", err, len(fg.commits))
		}
		r.Cfg.SovereignFQDN = dnsTestFQDN
		r.Cfg.Regions = regions.New(testRegionA)
		if err := r.syncDNSItems(ctx, "org-acme/wp", wp, true); err != nil || len(fg.commits) != 0 {
			t.Fatalf("err %v commits %d", err, len(fg.commits))
		}
	})
}

func primaryFile(app, primary string) []byte {
	return []byte("apiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nmetadata:\n  name: " + app +
		"\n  namespace: org-acme\nspec:\n  values:\n    openova:\n      topology:\n        primary: " + primary + "\n")
}

// TestFilesPrimary: the Primary the region files name, through every step
// of a transition (demote, data primary, peers).
func TestFilesPrimary(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name   string
		placed []string
		files  map[string]string // region → the Primary its file names
		want   string
	}{
		{"steady", []string{"a", "b", "c"}, map[string]string{"a": "a", "b": "a", "c": "a"}, "a"},
		{"demoted, three regions", []string{"a", "b", "c"}, map[string]string{"a": "b", "b": "a", "c": "a"}, "b"},
		{"demoted, placement order not the old Primary's", []string{"c", "b", "a"}, map[string]string{"a": "b", "b": "a", "c": "a"}, "b"},
		{"data primary claimed", []string{"a", "b", "c"}, map[string]string{"a": "b", "b": "b", "c": "a"}, "b"},
		{"peers moved", []string{"a", "b", "c"}, map[string]string{"a": "b", "b": "b", "c": "b"}, "b"},
		{"demoted, two regions", []string{"a", "b"}, map[string]string{"a": "b", "b": "a"}, "b"},
		{"one file missing", []string{"a", "b"}, map[string]string{"b": "b"}, "b"},
		{"files name an unplaced region", []string{"a", "b"}, map[string]string{"a": "z", "b": "z"}, "a"},
		{"no files", []string{"b", "a"}, nil, "b"},
		{"no placement", nil, nil, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fg := newFakeGitea()
			r := newReconciler(t, fg)
			for region, p := range tc.files {
				_, _, _ = fg.PutFile(ctx, "acme", "tenant", "main", regionfile.OrgLayout.AppPath(region, "wp"), primaryFile("wp", p), "")
			}
			if got := r.filesPrimary(ctx, "acme", "tenant", "main", regionfile.OrgLayout, "wp", tc.placed); got != tc.want {
				t.Fatalf("filesPrimary = %q, want %q", got, tc.want)
			}
		})
	}
}
