package handler

// The two ways an Organization is born, the console's form (step 7 of the
// provision pipeline) and a paid storefront order (POST
// /api/v1/internal/organizations), give it the same sign-in, and every
// Blueprint of the catalog that asks for that sign-in's Secret is told its
// address, whichever way it was. orgsignin is the rule the organization
// controller installs the sign-in by. A Blueprint whose chart takes the
// Organization's realm from openova.identity (ADR-0050) is told no address
// here: the application controller hands it over, and an address among the
// settings would win over it.

import (
	"context"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/orgsignin"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/orgintake"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

const bornSlug = "zeta"

// born is what a way of birth left in the cluster: the Organization, and the
// parameters of its Applications by Blueprint name.
type born struct {
	org  *unstructured.Unstructured
	apps map[string]map[string]any
}

func (f *intakeFixture) born(t *testing.T) born {
	t.Helper()
	ctx := context.Background()
	org, err := f.dyn.Resource(organizationGVR()).Get(ctx, bornSlug, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("the Organization: %v", err)
	}
	list, err := f.dyn.Resource(ApplicationGVR()).Namespace(bornSlug).List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	out := born{org: org, apps: map[string]map[string]any{}}
	for _, a := range list.Items {
		bp, _, _ := unstructured.NestedString(a.Object, "spec", "blueprintRef", "name")
		out.apps[bp], _, _ = unstructured.NestedMap(a.Object, "spec", "parameters")
	}
	return out
}

// bornByOrder goes through the storefront's route.
func bornByOrder(t *testing.T, parentDomain string) born {
	t.Helper()
	f := newIntakeFixture(t)
	f.controllerRan(t, bornSlug)
	body := order(bornSlug, "order-1", "m")
	body["parentDomain"] = parentDomain
	if code, ans := f.call(t, provisioningBearer, intakeJSON(t, body), false); code != http.StatusCreated {
		t.Fatalf("the order: %d %v", code, ans)
	}
	return f.born(t)
}

// bornByForm runs what the console's pipeline runs at its step 7.
func bornByForm(t *testing.T, parentDomain, sovereignFQDN string) born {
	t.Helper()
	f := newIntakeFixture(t)
	f.h.orgTenantDeps.OTECHFQDN = sovereignFQDN
	rec := store.OrganizationProvisionRecord{
		OrganizationID: "tenant-" + bornSlug, Subdomain: bornSlug, ParentDomain: parentDomain,
		DomainMode: store.OrganizationDomainFreeSubdomain, AdminEmail: "owner@" + bornSlug + ".example",
		CompanyName: "Org " + bornSlug, OTECHFQDN: sovereignFQDN, TenantNamespace: bornSlug, PlanSlug: "m",
	}
	f.h.createOrgOrganizationCR(context.Background(), rec)
	f.controllerRan(t, bornSlug)
	if apps, err := f.h.InstallInitialApplications(context.Background(), rec, orgintake.InitialApplicationsOf); err != nil || !apps.Complete() {
		t.Fatalf("the initial Applications: %+v %v", apps, err)
	}
	return f.born(t)
}

// signIn is the sign-in of the Organization by the rule the organization
// controller reads: its tenant id and its address.
func (b born) signIn(t *testing.T) (tenantID, issuer string) {
	t.Helper()
	field := func(path ...string) string {
		v, _, _ := unstructured.NestedString(b.org.Object, path...)
		return v
	}
	tenantID, ok := orgsignin.Own(b.org.GetLabels())
	if !ok {
		t.Fatalf("no sign-in of its own (labels %v)", b.org.GetLabels())
	}
	return tenantID, orgsignin.Issuer(field("spec", "slug"), orgsignin.Pool(field("spec", "tenantPublic", "parentDomain"), field("spec", "sovereignRef"), ""))
}

// addresses is every setting in v that is the address of an Organization's
// own sign-in.
func addresses(v any) []string {
	var out []string
	switch v := v.(type) {
	case string:
		if strings.HasPrefix(v, "https://keycloak.") && strings.Contains(v, "/realms/") {
			out = append(out, v)
		}
	case map[string]any:
		for _, e := range v {
			out = append(out, addresses(e)...)
		}
	case []any:
		for _, e := range v {
			out = append(out, addresses(e)...)
		}
	}
	return out
}

func TestBothBirthsHaveOneSignInAndEveryBlueprintThatAsksIsToldIt(t *testing.T) {
	asking, _ := signInsOfTheCatalog(t)
	for _, zone := range []struct{ name, parentDomain string }{{"a zone of the pool", "omani.homes"}, {"no zone: the Sovereign's own", ""}} {
		t.Run(zone.name, func(t *testing.T) {
			byOrder := bornByOrder(t, zone.parentDomain)
			fqdn, _, _ := unstructured.NestedString(byOrder.org.Object, "spec", "sovereignRef")
			if fqdn == "" {
				t.Fatal("vacuity: the order's Organization names no Sovereign")
			}
			byForm := bornByForm(t, zone.parentDomain, fqdn)
			id, issuer := byForm.signIn(t)
			if gotID, got := byOrder.signIn(t); gotID != id || got != issuer || issuer == "" {
				t.Fatalf("the order's sign-in is %s %q, the form's %s %q", gotID, got, id, issuer)
			}
			for way, b := range map[string]born{"the console's form": byForm, "a storefront order": byOrder} {
				for bp, takesTheRealm := range asking {
					params, ok := b.apps[bp]
					if !ok {
						t.Errorf("%s asks for the Organization's sign-in and no Application of %s was made by %s: "+
							"say here how such an Application is told the address", bp, bp, way)
						continue
					}
					if told := addresses(params); takesTheRealm != (len(told) == 0) {
						t.Errorf("%s, born by %s: takes the realm from the controller: %v; its settings name %q", bp, way, takesTheRealm, told)
					}
				}
				for bp, params := range b.apps {
					for _, got := range addresses(params) {
						if got != issuer {
							t.Errorf("%s, born by %s: told %q; the sign-in answers at %q", bp, way, got, issuer)
						}
					}
				}
			}
			if !reflect.DeepEqual(byOrder.apps, byForm.apps) {
				t.Errorf("the Applications' settings differ by birth:\norder %v\nform  %v", byOrder.apps, byForm.apps)
			}
		})
	}
}

// signInCatalog is where the charts of the catalog lie.
var signInCatalog = []string{"platform/*/chart", "products/*/chart", "products/*/charts/*"}

// A pull request that changes only a chart, its Blueprint or the shared rule starts
// the workflow that runs these tests: otherwise a new Blueprint that asks for
// the sign-in merges green and the next change of this module turns red.
func TestTheCatalogAndTheSignInRuleStartTheseTests(t *testing.T) {
	b, err := os.ReadFile("../../../../../../.github/workflows/test-bootstrap-api.yaml")
	if err != nil {
		t.Fatal(err)
	}
	on, _, _ := strings.Cut(string(b), "\njobs:")
	push, pull, ok := strings.Cut(on, "\n  pull_request:")
	if !ok {
		t.Fatal("vacuity: the workflow has no pull_request trigger")
	}
	for _, path := range []string{"core/controllers/pkg/orgsignin/**", "platform/*/chart/**", "products/*/chart/**", "products/*/charts/*/**", "platform/*/blueprint.yaml", "products/*/blueprint.yaml"} {
		for event, paths := range map[string]string{"push": push, "pull_request": pull} {
			if !strings.Contains(paths, "\n      - '"+path+"'\n") {
				t.Errorf("a change of %s does not start these tests on %s", path, event)
			}
		}
	}
}

var (
	signInSecretRE = regexp.MustCompile(`clientSecretName: "([a-z0-9-]+)"`)
	readsRealmRE   = regexp.MustCompile(`dig "openova" "identity" "(realm|issuerURL)"`)
	chartNameRE    = regexp.MustCompile(`(?m)^name:\s*"?([a-z0-9-]+)"?`)
)

// The application controller holds an Application back for the realm only where
// its Blueprint says so (spec.sso.waitForRealm). A chart that starts to read the
// realm, and whose Blueprint does not say so, is installed before its sign-in
// again; one that says so and does not read it waits for nothing.
func TestEveryChartThatReadsTheRealmSaysThatItWaitsForIt(t *testing.T) {
	_, realm := signInsOfTheCatalog(t)
	if len(realm) < 4 {
		t.Fatalf("vacuity: only %v read the realm", realm)
	}
	declared := map[string]bool{}
	for _, dir := range []string{"platform/*", "products/*"} {
		files, err := filepath.Glob(filepath.Join(filepath.FromSlash("../../../../../../"), dir, "blueprint.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			b, err := os.ReadFile(f) // #nosec G304 -- a Blueprint file of this repository
			if err != nil {
				t.Fatal(err)
			}
			var bp struct {
				Metadata struct{ Name string }
				Spec     struct {
					SSO struct {
						WaitForRealm bool `json:"waitForRealm"`
					}
				}
			}
			if err := yaml.Unmarshal(b, &bp); err != nil {
				t.Fatalf("%s: %v", f, err)
			}
			if bp.Spec.SSO.WaitForRealm {
				declared[bp.Metadata.Name] = true
			}
		}
	}
	if !reflect.DeepEqual(realm, declared) {
		t.Fatalf("these charts read the realm: %v; these Blueprints say that they wait for it: %v", realm, declared)
	}
}

// signInsOfTheCatalog walks every chart of the catalog. asking are the ones
// that read a client Secret the Organization's Keycloak writes, and whether
// they take the realm from openova.identity; realm are all that take it.
func signInsOfTheCatalog(t *testing.T) (asking, realm map[string]bool) {
	t.Helper()
	root := filepath.FromSlash("../../../../../../")
	read := func(p string) string {
		b, err := os.ReadFile(p) // #nosec G304 -- a chart file of this repository
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	var secrets []string
	for _, m := range signInSecretRE.FindAllStringSubmatch(read(filepath.Join(root, "platform/keycloak/chart/values.yaml")), -1) {
		secrets = append(secrets, m[1])
	}
	if len(secrets) < 3 {
		t.Fatalf("vacuity: the Keycloak chart names the client Secrets %v", secrets)
	}
	var charts []string
	for _, glob := range signInCatalog {
		found, err := filepath.Glob(filepath.Join(root, glob, "Chart.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		charts = append(charts, found...)
	}
	if len(charts) < 80 {
		t.Fatalf("vacuity: %d charts in the catalog", len(charts))
	}
	asking, realm = map[string]bool{}, map[string]bool{}
	for _, chart := range charts {
		name := chartNameRE.FindStringSubmatch(read(chart))
		if name == nil || name[1] == "bp-keycloak" {
			continue
		}
		dir, asks, reads := filepath.Dir(chart), false, false
		err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if n := d.Name(); n == "tests" || n == "charts" && p != dir || n == "node_modules" {
					return fs.SkipDir
				}
				return nil
			}
			if ext := filepath.Ext(p); (ext != ".yaml" && ext != ".tpl" && ext != ".json") || d.Name() == "Chart.yaml" {
				return nil
			}
			body := read(p)
			reads = reads || readsRealmRE.MatchString(body)
			for _, s := range secrets {
				asks = asks || strings.Contains(body, s)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if asks {
			asking[name[1]] = reads
		}
		if reads {
			realm[name[1]] = true
		}
	}
	for known, want := range map[string]bool{"bp-wordpress-tenant": true, "bp-stalwart-tenant": false} {
		if reads, asks := asking[known]; !asks || reads != want {
			t.Fatalf("vacuity: the walk found %v; want %s with %v", asking, known, want)
		}
	}
	return asking, realm
}
