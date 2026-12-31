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
	asking := blueprintsAskingForTheSignIn(t)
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

var (
	signInSecretRE = regexp.MustCompile(`clientSecretName: "([a-z0-9-]+)"`)
	readsRealmRE   = regexp.MustCompile(`dig "openova" "identity" "(realm|issuerURL)"`)
	chartNameRE    = regexp.MustCompile(`(?m)^name:\s*"?([a-z0-9-]+)"?`)
)

// blueprintsAskingForTheSignIn walks every chart of the catalog and names the
// ones that read a client Secret the Organization's Keycloak writes; the value
// says whether the chart takes the realm from openova.identity.
func blueprintsAskingForTheSignIn(t *testing.T) map[string]bool {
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
	for _, glob := range []string{"platform/*/chart/Chart.yaml", "products/*/chart/Chart.yaml", "products/*/charts/*/Chart.yaml"} {
		found, err := filepath.Glob(filepath.Join(root, glob))
		if err != nil {
			t.Fatal(err)
		}
		charts = append(charts, found...)
	}
	if len(charts) < 80 {
		t.Fatalf("vacuity: %d charts in the catalog", len(charts))
	}
	out := map[string]bool{}
	for _, chart := range charts {
		name := chartNameRE.FindStringSubmatch(read(chart))
		if name == nil || name[1] == "bp-keycloak" {
			continue
		}
		dir, asks, realm := filepath.Dir(chart), false, false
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
			realm = realm || readsRealmRE.MatchString(body)
			for _, s := range secrets {
				asks = asks || strings.Contains(body, s)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if asks {
			out[name[1]] = realm
		}
	}
	for known, want := range map[string]bool{"bp-wordpress-tenant": true, "bp-stalwart-tenant": false} {
		if realm, asks := out[known]; !asks || realm != want {
			t.Fatalf("vacuity: the walk found %v; want %s with %v", out, known, want)
		}
	}
	return out
}
