package passthrough

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

const fqdn = "otech.example"

func endpoint(host, protocol, visibility string, tls bool) Endpoint {
	return Endpoint{HostnameTemplate: host, Port: Port, Protocol: protocol, TLS: &tls, Visibility: visibility}
}

// TestLabels takes a label only from an endpoint served by TLS passthrough (443, tcp, tls, public)
// on a host <label>.{{.OrgDomain}}; another port, "console" and any other host form are never one.
func TestLabels(t *testing.T) {
	fingate := endpoint("fingate.{{.OrgDomain}}", "tcp", "public", true)
	smtp, imap, unset := endpoint("mail.{{.OrgDomain}}", "tcp", "public", true), endpoint("mail.{{.OrgDomain}}", "tcp", "public", true), fingate
	smtp.Port, imap.Port, unset.Port = 587, 993, 0
	for name, c := range map[string]struct {
		eps  []Endpoint
		want []string
	}{
		"bp-fingate's endpoint":  {[]Endpoint{fingate}, []string{"fingate"}},
		"spaced token":           {[]Endpoint{endpoint("fingate.{{ .OrgDomain }}", "tcp", "public", true)}, []string{"fingate"}},
		"twice is once":          {[]Endpoint{fingate, fingate}, []string{"fingate"}},
		"https is the gateway's": {[]Endpoint{endpoint("fingate.{{.OrgDomain}}", "https", "public", true)}, nil},
		"private":                {[]Endpoint{endpoint("fingate.{{.OrgDomain}}", "tcp", "private", true)}, nil},
		"no tls":                 {[]Endpoint{endpoint("fingate.{{.OrgDomain}}", "tcp", "public", false)}, nil},
		"smtp and imap":          {[]Endpoint{smtp, imap}, nil},
		"port unset":             {[]Endpoint{unset}, nil},
		"tls unset":              {[]Endpoint{{HostnameTemplate: "fingate.{{.OrgDomain}}", Protocol: "tcp", Visibility: "public"}}, nil},
		"the console host":       {[]Endpoint{endpoint("console.{{.OrgDomain}}", "tcp", "public", true)}, nil},
		"the Sovereign's domain": {[]Endpoint{endpoint("fingate.{{.SovereignFQDN}}", "tcp", "public", true)}, nil},
		"a deeper host":          {[]Endpoint{endpoint("a.fingate.{{.OrgDomain}}", "tcp", "public", true)}, nil},
		"not a label":            {[]Endpoint{endpoint("Fin_gate.{{.OrgDomain}}", "tcp", "public", true)}, nil},
		"no endpoint":            {nil, nil},
	} {
		if got := Labels(c.eps); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
}

// TestLabelsOfTheRepositoryBlueprints runs Labels over every Blueprint of the repository: bp-fingate
// is the only one with a passthrough host, so no other install writes a label or is refused for an
// Organization without a domain of its own (bp-stalwart-tenant, installed for every Organization).
func TestLabelsOfTheRepositoryBlueprints(t *testing.T) {
	var paths []string
	for _, dir := range []string{"platform", "products"} {
		m, err := filepath.Glob(filepath.Join("..", "..", "..", "..", "..", "..", dir, "*", "blueprint.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		paths = append(paths, m...)
	}
	if len(paths) < 50 {
		t.Fatalf("found %d blueprint.yaml files under platform/ and products/, want the repository's", len(paths))
	}
	got := map[string][]string{}
	for _, p := range paths {
		b, err := os.ReadFile(filepath.Clean(p))
		if err != nil {
			t.Fatal(err)
		}
		var bp struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Spec struct {
				Endpoints []Endpoint `json:"endpoints"`
			} `json:"spec"`
		}
		if err := yaml.Unmarshal(b, &bp); err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		if l := Labels(bp.Spec.Endpoints); l != nil {
			got[bp.Metadata.Name] = l
		}
	}
	if want := map[string][]string{"bp-fingate": {"fingate"}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("passthrough labels of the repository's Blueprints %v, want %v", got, want)
	}
}

// noCache shows nothing applied: the commit is what the tests read.
type noCache struct{}

func (noCache) Get(_, _, _, _ string) *unstructured.Unstructured { return nil }
func (noCache) Watch(string, string) (<-chan intent.CacheEvent, func()) {
	return make(chan intent.CacheEvent), func() {}
}

// organization is the file of Organization slug as the storefront writes it; parentDomain "" is
// one without a domain of its own.
func organization(slug, parentDomain string, hosts ...string) *unstructured.Unstructured {
	tp := map[string]any{}
	if parentDomain != "" {
		tp["parentDomain"], tp["subdomain"] = parentDomain, slug
	}
	if len(hosts) > 0 {
		list := make([]any, 0, len(hosts))
		for _, h := range hosts {
			list = append(list, h)
		}
		tp["passthroughHosts"] = list
	}
	spec := map[string]any{"slug": slug, "displayName": slug, "kind": "customer", "tier": "org", "planSlug": "s", "billingMode": "real",
		"sovereignRef": fqdn, "owners": []any{map[string]any{"email": "owner@" + slug + ".example", "role": "owner"}}}
	if len(tp) > 0 {
		spec["tenantPublic"] = tp
	}
	return &unstructured.Unstructured{Object: map[string]any{"apiVersion": "orgs.openova.io/v1", "kind": "Organization",
		"metadata": map[string]any{"name": slug}, "spec": spec}}
}

// fixture holds the files of acme (own domain omani.homes), beta (no domain of its own) and full
// (four passthrough labels).
func fixture(t *testing.T) (*fake.Writer, func(context.Context) (intent.Deps, error)) {
	t.Helper()
	w := fake.New()
	t.Cleanup(w.Close)
	for _, o := range []*unstructured.Unstructured{organization("acme", "omani.homes"), organization("beta", ""), organization("full", "omani.homes", "a", "b", "c", "d")} {
		b, err := intent.Serialize(o)
		if err != nil {
			t.Fatal(err)
		}
		w.Put(intent.OfferRepo, intent.OrganizationPath(fqdn, o.GetName()), b)
	}
	return w, func(context.Context) (intent.Deps, error) {
		return intent.Deps{Git: w, Cache: noCache{}, ClusterID: "sim", FQDN: fqdn, SyncWait: 20 * time.Millisecond}, nil
	}
}

func file(t *testing.T, w *fake.Writer, slug string) *unstructured.Unstructured {
	t.Helper()
	b, _, err := w.Read(context.Background(), gitwrite.FleetIntent(fqdn), intent.OfferRepo, intent.OrganizationPath(fqdn, slug))
	j, jerr := yaml.YAMLToJSON(b)
	obj := &unstructured.Unstructured{}
	if err == nil && jerr == nil {
		err = obj.UnmarshalJSON(j)
	}
	if err != nil || jerr != nil {
		t.Fatalf("read the file of Organization %s: %v %v", slug, err, jerr)
	}
	return obj
}

// TestInstallCommitsTheLabelOnceBeforeTheApplication writes fingate into acme's file in one commit
// before the Application's commit runs, and keeps every other field; a second install commits no
// label, and a Blueprint without a passthrough endpoint none at all.
func TestInstallCommitsTheLabelOnceBeforeTheApplication(t *testing.T) {
	w, deps := fixture(t)
	ctx, author := context.Background(), gitwrite.Identity{Name: "owner", Email: "owner@acme.example"}
	before := file(t, w, "acme")
	eps := []map[string]any{{"name": "api", "hostnameTemplate": "fingate.{{.OrgDomain}}", "port": 443, "protocol": "tcp", "tls": true, "visibility": "public"}}
	ran := 0
	commit := func() (intent.Outcome, error) {
		if ran++; len(w.Commits()) != ran {
			t.Fatalf("the Application commit ran after %d commits, want the label's commit first", len(w.Commits()))
		}
		return intent.Outcome{}, nil
	}
	if _, err := Install(ctx, deps, "acme", eps, author, commit); err != nil || ran != 1 {
		t.Fatalf("first install: %v, commit ran %d times", err, ran)
	}
	after := file(t, w, "acme")
	hosts, _, _ := unstructured.NestedStringSlice(after.Object, "spec", "tenantPublic", "passthroughHosts")
	if !reflect.DeepEqual(hosts, []string{"fingate"}) {
		t.Fatalf("passthroughHosts %v, want [fingate]", hosts)
	}
	unstructured.RemoveNestedField(after.Object, "spec", "tenantPublic", "passthroughHosts")
	if !reflect.DeepEqual(before.Object["spec"], after.Object["spec"]) {
		t.Fatalf("the write changed another field:\n%v\n%v", before.Object["spec"], after.Object["spec"])
	}
	if err := Write(ctx, deps, "acme", []string{"fingate"}, author); err != nil || len(w.Commits()) != 1 {
		t.Fatalf("second install: %v, %d commits in all, want 1", err, len(w.Commits()))
	}
	if err := Write(ctx, deps, "acme", nil, author); err != nil || len(w.Commits()) != 1 {
		t.Fatalf("no label: %v, %d commits", err, len(w.Commits()))
	}
}

// TestInstallAsksForTheOpenBankingRealmProfile: the commit that lists the open-banking product's
// label asks for the realm profile its partner clients and its consent step need, and keeps the
// other annotations. An Organization that listed the label before gets the request with its next
// install; one that asks already takes no commit, and another product's host asks for nothing.
func TestInstallAsksForTheOpenBankingRealmProfile(t *testing.T) {
	w, deps := fixture(t)
	ctx, author := context.Background(), gitwrite.Identity{Name: "owner", Email: "owner@acme.example"}
	listed := organization("listed", "omani.homes", "fingate")
	listed.SetAnnotations(map[string]string{"example.org/kept": "yes"})
	b, err := intent.Serialize(listed)
	if err != nil {
		t.Fatal(err)
	}
	w.Put(intent.OfferRepo, intent.OrganizationPath(fqdn, "listed"), b)
	for _, c := range []struct {
		org, label string
		commits    int
		want       string
	}{
		{"acme", "other", 1, ""},
		{"acme", "fingate", 2, "open-banking"},
		{"acme", "fingate", 2, "open-banking"},
		{"listed", "fingate", 3, "open-banking"},
	} {
		if err := Write(ctx, deps, c.org, []string{c.label}, author); err != nil {
			t.Fatalf("%s %s: %v", c.org, c.label, err)
		}
		if got := file(t, w, c.org).GetAnnotations()["orgs.openova.io/realm-profile"]; got != c.want || len(w.Commits()) != c.commits {
			t.Errorf("%s %s: realm profile %q after %d commits, want %q after %d", c.org, c.label, got, len(w.Commits()), c.want, c.commits)
		}
	}
	after := file(t, w, "listed")
	if after.GetAnnotations()["example.org/kept"] != "yes" {
		t.Errorf("the write lost an annotation: %v", after.GetAnnotations())
	}
	if hosts, _, _ := unstructured.NestedStringSlice(after.Object, "spec", "tenantPublic", "passthroughHosts"); !reflect.DeepEqual(hosts, []string{"fingate"}) {
		t.Errorf("passthroughHosts %v, want [fingate]", hosts)
	}
}

// TestInstallRefuses refuses, without a commit and without the Application's commit, an
// Organization without a domain of its own and one that lists four labels already (422), and one
// without a file (404).
func TestInstallRefuses(t *testing.T) {
	w, deps := fixture(t)
	eps := []Endpoint{endpoint("fingate.{{.OrgDomain}}", "tcp", "public", true)}
	for org, status := range map[string]int{"beta": 422, "full": 422, "gone": 404} {
		_, err := Install(context.Background(), deps, org, eps, gitwrite.Identity{Name: "owner"}, func() (intent.Outcome, error) {
			t.Errorf("%s: the Application commit ran", org)
			return intent.Outcome{}, nil
		})
		var schema *intent.SchemaError
		if got, _ := intent.Refusal(err); got != status || (status == 422 && !errors.As(err, &schema)) {
			t.Errorf("%s: %v answers %d, want %d", org, err, got, status)
		}
	}
	if n := len(w.Commits()); n != 0 {
		t.Fatalf("the refusals made %d commits", n)
	}
}
