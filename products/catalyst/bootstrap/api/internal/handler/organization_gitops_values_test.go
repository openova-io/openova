package handler

import (
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// typedNames are names of an Organization as a person may type them.
var typedNames = []string{
	"Acme: Bau",
	"Acme # Co",
	"Acme\n      Bau",
	"Acme\nBau",
	`"Acme" 'Co' \ & <b>`,
	"- Acme",
	"yes",
	"123",
	" Acme ",
	"Müller & Söhne 株式会社",
}

func recordNamed(name string) store.OrganizationProvisionRecord {
	return store.OrganizationProvisionRecord{
		OrganizationID:  "t-acme",
		Subdomain:       "acme",
		DomainMode:      store.OrganizationDomainFreeSubdomain,
		AdminEmail:      "admin@acme.test",
		CompanyName:     name,
		OTECHFQDN:       "otech.example",
		TenantNamespace: "org-t-acme",
	}
}

// overlayDocuments renders the first content of rec and reads every document.
func overlayDocuments(t *testing.T, rec store.OrganizationProvisionRecord) map[string]map[string]any {
	t.Helper()
	files, err := renderOrganizationOverlay(rec, OrganizationChartVersions{})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	docs := make(map[string]map[string]any, len(files))
	for name, body := range files {
		var doc map[string]any
		if err := yaml.UnmarshalStrict([]byte(body), &doc); err != nil {
			t.Fatalf("%s with %q does not parse: %v", name, rec.CompanyName, err)
		}
		docs[name] = doc
	}
	return docs
}

// flatten lists every leaf of a document by its path.
func flatten(path string, v any, out map[string]any) {
	switch x := v.(type) {
	case map[string]any:
		for k, child := range x {
			flatten(path+"/"+k, child, out)
		}
	case []any:
		for _, child := range x {
			flatten(path+"/-", child, out)
		}
	default:
		out[path] = x
	}
}

func flat(doc map[string]any) map[string]any {
	out := map[string]any{}
	flatten("", doc, out)
	return out
}

// The first content of an Organization holds the name as typed.
func TestRenderOrganizationOverlay_HoldsTheNameAsTyped(t *testing.T) {
	const plain = "Plain Name"
	want := overlayDocuments(t, recordNamed(plain))
	for _, name := range typedNames {
		got := overlayDocuments(t, recordNamed(name))
		held := 0
		for file, doc := range want {
			w, g := flat(doc), flat(got[file])
			for path, v := range w {
				if v == plain {
					w[path] = name
					held++
				}
			}
			if !reflect.DeepEqual(w, g) {
				t.Errorf("%s with the name %q:\ngot  %v\nwant %v", file, name, g, w)
			}
		}
		if held == 0 {
			t.Fatal("no document holds the name")
		}
		files, err := renderOrganizationOverlay(recordNamed(name), OrganizationChartVersions{})
		if err != nil {
			t.Fatal(err)
		}
		if apps, err := funnelApplicationsFromOverlay(files); err != nil || len(apps) != len(want) {
			t.Errorf("%q: %d initial applications, %v; want %d", name, len(apps), err, len(want))
		}
	}
}

// Every value is written the same way.
func TestRenderOrganizationOverlay_WritesEveryValueTheSameWay(t *testing.T) {
	const odd = "Bau: Acme # 1\nsecond line: \"2\""
	keys := func(docs map[string]map[string]any) map[string][]string {
		out := map[string][]string{}
		for file, doc := range docs {
			out[file] = slices.Sorted(maps.Keys(flat(doc)))
		}
		return out
	}
	for _, mode := range []store.OrganizationDomainMode{store.OrganizationDomainFreeSubdomain, store.OrganizationDomainBYO} {
		plain := recordNamed("Plain Name")
		plain.DomainMode, plain.BYODomain = mode, "acme.example"
		t.Setenv("CATALYST_VCLUSTER_IMAGE_REGISTRY", "")
		want := keys(overlayDocuments(t, plain))
		changed := map[string]func(*store.OrganizationProvisionRecord){
			"address":   func(r *store.OrganizationProvisionRecord) { r.AdminEmail = odd },
			"subdomain": func(r *store.OrganizationProvisionRecord) { r.Subdomain = odd },
			"domain":    func(r *store.OrganizationProvisionRecord) { r.BYODomain = odd },
			"parent":    func(r *store.OrganizationProvisionRecord) { r.ParentDomain = odd },
			"platform":  func(r *store.OrganizationProvisionRecord) { r.OTECHFQDN = odd },
			"namespace": func(r *store.OrganizationProvisionRecord) { r.TenantNamespace = odd },
			"registry": func(*store.OrganizationProvisionRecord) {
				t.Setenv("CATALYST_VCLUSTER_IMAGE_REGISTRY", odd)
			},
		}
		for what, change := range changed {
			rec := plain
			t.Setenv("CATALYST_VCLUSTER_IMAGE_REGISTRY", "")
			change(&rec)
			if got := keys(overlayDocuments(t, rec)); !reflect.DeepEqual(got, want) {
				t.Errorf("mode %s, %s: keys\ngot  %v\nwant %v", mode, what, got, want)
			}
		}
	}
}

// No action of a template writes a value without the encoder.
func TestOrganizationTemplates_EncodeEveryValue(t *testing.T) {
	for name, tpl := range orgTenantTemplates {
		for _, rest := range strings.Split(tpl, "{{")[1:] {
			action, _, _ := strings.Cut(rest, "}}")
			switch word, _, _ := strings.Cut(strings.Trim(action, "- "), " "); word {
			case "yaml", "if", "else", "end", "range", "with":
			default:
				t.Errorf("%s: {{%s}} writes a value without the encoder", name, action)
			}
		}
	}
}
