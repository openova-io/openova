package controller

// An Organization gets the same sign-in whatever way it was born: the console's
// form and a paid storefront order differ in one label (openova.io/source),
// which nothing in the controller reads.

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	orgapi "github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
	"github.com/openova-io/openova/core/controllers/pkg/gitea"
	"github.com/openova-io/openova/core/controllers/pkg/orgsignin"
)

// bornBy is the sample Organization as the maker source writes it.
func bornBy(source string) *orgapi.Organization {
	org := sampleOrg()
	org.Labels = map[string]string{orgSourceLabel: source, orgTenantIDLabel: "org-9c21"}
	return org
}

// treeOf reconciles org over repo files that lie there already (nil: none) and
// returns the Organization's files.
func treeOf(t *testing.T, org *orgapi.Organization, standing map[string]string) map[string]string {
	t.Helper()
	kit, _ := kitKeycloakRelease(t)
	r, gs, _ := makeReconciler(t, org, kit)
	gs.orgs["acme"] = gitea.Org{ID: 42, Username: "acme", FullName: "ACME Corp"}
	gs.repos["acme/catalyst-tenant"] = gitea.Repo{ID: 7, Name: "catalyst-tenant", FullName: "acme/catalyst-tenant", DefaultBranch: "main"}
	for k, c := range standing {
		gs.files[k] = fileEntry{sha: "standing", content: []byte(c)}
	}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "acme"}}); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	out := map[string]string{}
	for k, f := range gs.files {
		out[k] = string(f.content)
	}
	return out
}

func signInFile(files map[string]string) (path, content string) {
	for k, c := range files {
		if strings.HasSuffix(k, "/"+orgsignin.Release+".yaml") {
			return k, c
		}
	}
	return "", ""
}

func TestBothBirthsGetTheSameSignIn(t *testing.T) {
	console := treeOf(t, bornBy(orgSourceFunnel), nil)
	path, release := signInFile(console)
	if path == "" || !strings.Contains(release, "name: "+orgsignin.Release+"\n") {
		t.Fatalf("vacuity: the console's Organization has no sign-in release (%q)", path)
	}
	storefront := treeOf(t, bornBy(orgSourceStorefront), nil)
	if !reflect.DeepEqual(storefront, console) {
		for k := range console {
			if storefront[k] != console[k] {
				t.Errorf("%s: a storefront order's Organization gets another file than the console's", k)
			}
		}
		t.Fatalf("the two births differ: %d files from the storefront, %d from the console", len(storefront), len(console))
	}
	plain := sampleOrg()
	if p, _ := signInFile(treeOf(t, plain, nil)); p != "" {
		t.Errorf("an Organization without a tenant id got a sign-in of its own: %s", p)
	}
}

// A standing Organization born by an order before this rule has every file but
// the sign-in's: its next reconcile writes them, without a hand.
func TestAStandingStorefrontOrganizationGetsItsSignInAtTheNextReconcile(t *testing.T) {
	standing := treeOf(t, sampleOrg(), nil)
	if p, _ := signInFile(standing); p != "" || len(standing) == 0 {
		t.Fatalf("vacuity: the standing tree has %d files and the sign-in %q", len(standing), p)
	}
	path, _ := signInFile(treeOf(t, bornBy(orgSourceStorefront), standing))
	if path == "" {
		t.Fatal("the next reconcile wrote no sign-in")
	}
}

// The events that release or renew a sign-in name the Organizations of both births.
func TestTheSignInsEventsNameBothBirths(t *testing.T) {
	kit, _ := kitKeycloakRelease(t)
	store := bornBy(orgSourceStorefront)
	form := bornBy(orgSourceFunnel)
	form.Name, form.UID = "beta", "00000000-0000-0000-0000-000000000002"
	plain := sampleOrg()
	plain.Name, plain.UID = "gamma", "00000000-0000-0000-0000-000000000003"
	r, _, _ := makeReconciler(t, store, form, plain, kit)
	want := []reconcile.Request{{NamespacedName: types.NamespacedName{Name: "acme"}}, {NamespacedName: types.NamespacedName{Name: "beta"}}}
	if got := r.organizationsWithOwnSignIn(context.Background(), "a test"); !reflect.DeepEqual(got, want) {
		t.Fatalf("the sign-in's events name %v, want %v", got, want)
	}
}
