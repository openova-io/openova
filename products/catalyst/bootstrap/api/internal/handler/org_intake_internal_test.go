// org_intake_internal_test.go — CTL-205: POST /api/v1/internal/organizations,
// the storefront's door, through the real route (package orgintake) and the
// real commit of the initial Applications (InstallInitialApplications →
// createApplicationInstance → intent.CreateApplications). The Organization's
// file goes through an orgFluxSim, the Application files through a fluxSim;
// both apply to one fake cluster, as Flux does. The TokenReview is the
// reactor the other internal routes' tests use.
package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes"
	fakek8s "k8s.io/client-go/kubernetes/fake"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/orgintake"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// initialBlueprints are the Blueprints of the plans' initial Applications.
var initialBlueprints = []string{"bp-agenity", "bp-newapi", "bp-openclaw", "bp-stalwart-tenant", "bp-wordpress-tenant"}

// initialNames are the Applications every plan names (orgintake's list).
var initialNames = []string{"agenity", "newapi", "openclaw", "stalwart-tenant", "wordpress-tenant"}

// nsCache answers the namespace kind from the fake cluster, as the informer
// cache does, and every other kind from the Organization sim.
type nsCache struct {
	intent.ObjectCache
	cluster dynamic.Interface
}

func (c nsCache) Get(id, kind, ns, name string) *unstructured.Unstructured {
	if kind != "namespace" {
		return c.ObjectCache.Get(id, kind, ns, name)
	}
	o, err := c.cluster.Resource(schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		return nil
	}
	return o
}

// intakeFixture is the route over a Handler whose cluster holds the
// Blueprints of the initial Applications and the Organization acme.
type intakeFixture struct {
	h    *Handler
	dyn  *dynamicfake.FakeDynamicClient
	core *fakek8s.Clientset
	org  *orgFluxSim
	app  *fluxSim
	rt   *orgintake.Route
	env  map[string]string
}

func newIntakeFixture(t *testing.T) *intakeFixture {
	t.Helper()
	var seed []runtime.Object
	for _, bp := range initialBlueprints {
		seed = append(seed, refTestBlueprint(bp))
	}
	h, dyn := newTestHandlerWithEndpoint(t, seed...)
	h.orgTenantDeps.GitOps = DefaultOrganizationGitOpsWriter{}
	f := &intakeFixture{h: h, dyn: dyn, core: fakek8s.NewSimpleClientset(), env: map[string]string{}}
	f.org = wireOrgFluxSim(t, h, dyn)
	d, err := h.appIntent(context.Background(), "acme")
	if err != nil {
		t.Fatal(err)
	}
	f.app = d.Git.(*fluxSim)
	installTokenReviewReactor(t, f.core, orgintake.ProvisioningServiceAccount)
	orgs := func(ctx context.Context) (intent.Deps, error) {
		d, err := f.org.deps(ctx)
		d.Cache = nsCache{ObjectCache: d.Cache, cluster: dyn}
		return d, err
	}
	f.rt = orgintake.New(silentLogger(), func() (kubernetes.Interface, error) { return f.core, nil }, orgs,
		h.InstallInitialApplications, func(k string) string { return f.env[k] })
	return f
}

// controllerRan stands in for the organization-controller: the namespace
// and the Environment of Organization slug exist.
func (f *intakeFixture) controllerRan(t *testing.T, slug string) {
	t.Helper()
	ctx := context.Background()
	if _, err := f.dyn.Resource(schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}).Create(ctx, refTestNamespace(slug), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.dyn.Resource(EnvironmentGVR()).Create(ctx, refTestEnvironment(slug+"-prod", slug, "prod"), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
}

// call sends one request with the given Authorization header (none when "")
// and returns the status and the decoded answer.
func (f *intakeFixture) call(t *testing.T, auth string, body []byte, cookie bool) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/internal/organizations", bytes.NewReader(body))
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	if cookie {
		req.AddCookie(&http.Cookie{Name: "catalyst_session", Value: "a-user-session-jwt"})
	}
	rec := httptest.NewRecorder()
	f.rt.HandleCreate(rec, req)
	out := map[string]any{}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("the answer is not JSON: %q", rec.Body.String())
	}
	return rec.Code, out
}

// orgCommits counts the commits to the fleet repository (the Organization
// files) and appCommits those to the Organization's own repository.
func (f *intakeFixture) orgCommits() int { return len(f.org.Commits()) }

func (f *intakeFixture) appCommits(slug string) int {
	n := 0
	for _, c := range f.app.Commits() {
		if c.Repo.Owner == slug {
			n++
		}
	}
	return n
}

// order is a body of the route.
func order(slug, orderID, plan string) map[string]any {
	return map[string]any{
		"slug": slug, "displayName": "Org " + slug, "ownerEmail": "owner@" + slug + ".example", "parentDomain": "omani.homes",
		"planSlug": plan, "tenantID": "tenant-" + slug,
		"commerce": map[string]any{"packageSKU": "plan." + plan, "addons": []any{"addon.backup"}, "priceSource": "offer:7", "orderID": orderID},
	}
}

func intakeJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

const provisioningBearer = "Bearer provisioning-token"

// TestInternalOrgCreate_AnOrderIsAcceptedOnce — the one table of the order
// cases, each a sequence of calls through the real handler: the status of
// each call, the Organization commits and Application commits after it.
func TestInternalOrgCreate_AnOrderIsAcceptedOnce(t *testing.T) {
	type step struct {
		body       map[string]any
		controller bool // the organization-controller made the namespace before this call
		want       int
		status     string // the answer's status or error
		orgCommits int    // total, after the call
		appCommits int    // total of the Organization zeta, after the call
		committed  int    // Applications this call committed
		waiting    int
	}
	cases := []struct {
		name  string
		steps []step
	}{
		{"a new order: the Organization and its five initial Applications (no cart)", []step{
			{order("zeta", "order-1", "m"), true, http.StatusCreated, "accepted", 1, 5, 5, 0},
		}},
		{"the same order twice: one Organization, no second commit, already-accepted", []step{
			{order("zeta", "order-1", "m"), true, http.StatusCreated, "accepted", 1, 5, 5, 0},
			{order("zeta", "order-1", "m"), false, http.StatusOK, "already-accepted", 1, 5, 0, 0},
		}},
		{"two orders for one name: the first wins, the second is told", []step{
			{order("zeta", "order-1", "m"), true, http.StatusCreated, "accepted", 1, 5, 5, 0},
			{order("zeta", "order-2", "m"), false, http.StatusConflict, "organization-taken", 1, 5, 0, 0},
		}},
		{"the second order first in its own name, after the first was half done", []step{
			{order("zeta", "order-1", "m"), false, http.StatusAccepted, "accepted", 1, 0, 0, 5},
			{order("zeta", "order-2", "l"), false, http.StatusConflict, "organization-taken", 1, 0, 0, 0},
		}},
		{"half way (file committed, namespace not there) is repaired by the same call", []step{
			{order("zeta", "order-1", "s"), false, http.StatusAccepted, "accepted", 1, 0, 0, 5},
			{order("zeta", "order-1", "s"), true, http.StatusOK, "already-accepted", 1, 5, 5, 0},
			{order("zeta", "order-1", "s"), false, http.StatusOK, "already-accepted", 1, 5, 0, 0},
		}},
		{"a live Organization without a file is not taken over", []step{
			{order("acme", "order-1", "m"), false, http.StatusConflict, "organization-exists", 0, 0, 0, 0},
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newIntakeFixture(t)
			if strings.HasPrefix(tc.name, "a live Organization") {
				f.org.once.Do(func() {}) // acme runs and Git has no file of it
			}
			var first map[string]any
			for i, s := range tc.steps {
				slug := s.body["slug"].(string)
				if s.controller {
					f.controllerRan(t, slug)
				}
				code, ans := f.call(t, provisioningBearer, intakeJSON(t, s.body), false)
				got := ans["status"]
				if got == nil {
					got = ans["error"]
				}
				apps, _ := ans["applications"].(map[string]any)
				committed, _ := apps["committed"].([]any)
				waiting, _ := apps["waiting"].([]any)
				if code != s.want || got != s.status || f.orgCommits() != s.orgCommits || f.appCommits("zeta") != s.appCommits ||
					len(committed) != s.committed || len(waiting) != s.waiting {
					t.Fatalf("step %d: %d %v; org commits %d, app commits %d, committed %d, waiting %d; want %d %s %d %d %d %d\nanswer %v",
						i, code, got, f.orgCommits(), f.appCommits("zeta"), len(committed), len(waiting),
						s.want, s.status, s.orgCommits, s.appCommits, s.committed, s.waiting, ans)
				}
				for _, w := range waiting {
					// Every waiting case of the table is a namespace the
					// controller has not made yet: the route waited on the
					// cache for it and did not try the commit.
					if reason, _ := w.(map[string]any)["reason"].(string); !strings.Contains(reason, "the namespace "+slug+" of the Organization does not exist yet") {
						t.Fatalf("step %d: waiting for %v, want the namespace %s", i, w, slug)
					}
				}
				if code == http.StatusConflict && !strings.Contains(ans["detail"].(string), "nothing was committed") {
					t.Fatalf("step %d: the refusal is not a sentence the storefront can read: %v", i, ans)
				}
				if detail, _ := ans["detail"].(string); got == "already-accepted" && strings.Contains(detail, "nothing more to commit") != (len(committed) == 0) {
					t.Fatalf("step %d: %q does not say what this call committed (%v)", i, detail, committed)
				}
				if first == nil && code < 300 {
					first = ans
				} else if code < 300 {
					// A repeat answers with the first answer's result.
					for _, k := range []string{"organization", "order", "planSlug", "path", "changeId"} {
						if ans[k] != first[k] {
							t.Fatalf("step %d: %s = %v, the first answer said %v", i, k, ans[k], first[k])
						}
					}
				}
			}
		})
	}
}

// TestInternalOrgCreate_TheCommerceBlockIsWrittenUnchanged — every key of the
// block, an unknown one included, reaches the committed file as it came in;
// nothing is added, dropped or rewritten.
func TestInternalOrgCreate_TheCommerceBlockIsWrittenUnchanged(t *testing.T) {
	f := newIntakeFixture(t)
	f.controllerRan(t, "zeta")
	block := `{"packageSKU":"plan.m","addons":["addon.backup","addon.dedicated-ip"],"priceSource":"offer:7",` +
		`"orderID":"order-1","overageMode":"grow","growCeiling":{"vcpu":4,"memoryGB":8.5},"spendLimitMonth":"25.000",` +
		`"prepaidAmount":"4.490","a-field-of-a-later-billing-package":{"kept":[1,"two",true]}}`
	body := `{"slug":"zeta","ownerEmail":"owner@zeta.example","planSlug":"m","tenantID":"tenant-zeta","commerce":` + block + `}`
	if code, ans := f.call(t, provisioningBearer, []byte(body), false); code != http.StatusCreated {
		t.Fatalf("%d %v", code, ans)
	}
	file := f.org.orgFile(t, "zeta")
	got, _ := json.Marshal(file.Object["spec"].(map[string]any)["commerce"])
	var want, have any
	_ = json.Unmarshal([]byte(block), &want)
	_ = json.Unmarshal(got, &have)
	if !reflect.DeepEqual(want, have) {
		t.Fatalf("the file's commerce block %s is not the block that came in %s", got, block)
	}
	spec := file.Object["spec"].(map[string]any)
	if spec["planSlug"] != "m" || spec["sovereignRef"] != orgSimFQDN || file.GetLabels()["openova.io/tenant-id"] != "tenant-zeta" ||
		spec["displayName"] != "zeta" || spec["tier"] != "org" || spec["billingMode"] != "real" || spec["kind"] != "customer" {
		t.Fatalf("the Organization file = %v", file.Object)
	}
}

// TestInternalOrgCreate_RefusedBodiesCommitNothing — each malformed or
// oversized body is refused with a sentence and commits nothing.
func TestInternalOrgCreate_RefusedBodiesCommitNothing(t *testing.T) {
	big := strings.Repeat("x", orgintake.MaxCommerce)
	cases := []struct {
		name, body, code string
		want             int
	}{
		{"not JSON", `{"slug":`, "invalid-body", http.StatusBadRequest},
		{"an unknown top-level field", `{"slug":"zeta","ownerEmail":"o@z.example","planSlug":"m","tenantID":"t","plan":"m"}`, "invalid-body", http.StatusBadRequest},
		{"two JSON values", `{"slug":"zeta","ownerEmail":"o@z.example","planSlug":"m","tenantID":"t"}{}`, "invalid-body", http.StatusBadRequest},
		{"the block is a list", `{"slug":"zeta","ownerEmail":"o@z.example","planSlug":"m","tenantID":"t","commerce":["orderID"]}`, "invalid-commerce", http.StatusBadRequest},
		{"the block is a string", `{"slug":"zeta","ownerEmail":"o@z.example","planSlug":"m","tenantID":"t","commerce":"order-1"}`, "invalid-commerce", http.StatusBadRequest},
		{"the block has no orderID", `{"slug":"zeta","ownerEmail":"o@z.example","planSlug":"m","tenantID":"t","commerce":{"packageSKU":"plan.m"}}`, "commerce-without-order", http.StatusUnprocessableEntity},
		{"the orderID is not a string", `{"slug":"zeta","ownerEmail":"o@z.example","planSlug":"m","tenantID":"t","commerce":{"orderID":7}}`, "commerce-without-order", http.StatusUnprocessableEntity},
		{"the block is too large", `{"slug":"zeta","ownerEmail":"o@z.example","planSlug":"m","tenantID":"t","commerce":{"orderID":"o","note":"` + big + `"}}`, "commerce-too-large", http.StatusRequestEntityTooLarge},
		{"the body is too large", `{"slug":"zeta","ownerEmail":"o@z.example","planSlug":"m","tenantID":"t","displayName":"` + strings.Repeat("y", orgintake.MaxBody) + `"}`, "body-too-large", http.StatusRequestEntityTooLarge},
		{"a block that fails the Organization's schema", `{"slug":"zeta","ownerEmail":"o@z.example","planSlug":"m","tenantID":"t","commerce":{"orderID":"o","overageMode":"sometimes"}}`, "schema-invalid", http.StatusUnprocessableEntity},
		{"an unknown plan", `{"slug":"zeta","ownerEmail":"o@z.example","planSlug":"flexi","tenantID":"t"}`, "unknown-plan", http.StatusUnprocessableEntity},
		{"no plan", `{"slug":"zeta","ownerEmail":"o@z.example","tenantID":"t"}`, "unknown-plan", http.StatusUnprocessableEntity},
		{"a product of the cart the table does not know", `{"slug":"zeta","ownerEmail":"o@z.example","planSlug":"m","tenantID":"t","installedByProvisioning":["wordpress","no-such-app"]}`, "unknown-product", http.StatusUnprocessableEntity},
		{"a slug that fails the rule", `{"slug":"1zeta","ownerEmail":"o@z.example","planSlug":"m","tenantID":"t"}`, "invalid-slug", http.StatusUnprocessableEntity},
		{"no owner", `{"slug":"zeta","planSlug":"m","tenantID":"t"}`, "invalid-owner-email", http.StatusUnprocessableEntity},
		{"no tenant", `{"slug":"zeta","ownerEmail":"o@z.example","planSlug":"m"}`, "invalid-tenant-id", http.StatusUnprocessableEntity},
		{"an event id that is not a label value", `{"slug":"zeta","ownerEmail":"o@z.example","planSlug":"m","tenantID":"t","eventID":"evt 1","commerce":{"packageSKU":"plan.m"}}`, "invalid-event-id", http.StatusUnprocessableEntity},
		{"a parent domain that is not a name", `{"slug":"zeta","ownerEmail":"o@z.example","planSlug":"m","tenantID":"t","parentDomain":"Omani Homes"}`, "invalid-parent-domain", http.StatusUnprocessableEntity},
		{"an unknown tier", `{"slug":"zeta","ownerEmail":"o@z.example","planSlug":"m","tenantID":"t","tier":"gold"}`, "invalid-tier", http.StatusUnprocessableEntity},
		{"an unknown billing mode", `{"slug":"zeta","ownerEmail":"o@z.example","planSlug":"m","tenantID":"t","billingMode":"free"}`, "invalid-billing-mode", http.StatusUnprocessableEntity},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newIntakeFixture(t)
			f.controllerRan(t, "zeta")
			code, ans := f.call(t, provisioningBearer, []byte(tc.body), false)
			detail, _ := ans["detail"].(string)
			if ans["message"] != nil {
				detail, _ = ans["message"].(string)
			}
			if code != tc.want || ans["error"] != tc.code || detail == "" {
				t.Fatalf("%d %v, want %d %s with a sentence", code, ans, tc.want, tc.code)
			}
			if f.orgCommits() != 0 || f.appCommits("zeta") != 0 || f.org.orgFile(t, "zeta") != nil {
				t.Fatalf("a refused body committed: %d Organization, %d Application commits", f.orgCommits(), f.appCommits("zeta"))
			}
		})
	}
}

// TestInternalOrgCreate_OnlyTheProvisioningServiceMayCall — a refusal per
// caller that is not the provisioning service; each commits nothing.
func TestInternalOrgCreate_OnlyTheProvisioningServiceMayCall(t *testing.T) {
	body := order("zeta", "order-1", "m")
	cases := []struct {
		name, auth, reviewed string // reviewed: the username the TokenReview resolves, "" to reject the token
		cookie               bool
		want                 int
		code                 string
	}{
		{"no credential", "", orgintake.ProvisioningServiceAccount, false, http.StatusUnauthorized, "missing-bearer"},
		{"a user's session cookie", "", orgintake.ProvisioningServiceAccount, true, http.StatusUnauthorized, "missing-bearer"},
		{"a user's session token as the bearer", "Bearer a-user-session-jwt", "", false, http.StatusBadGateway, "token-review-failed"},
		{"another service's identity", "Bearer chargeback-token", "system:serviceaccount:chargeback:chargeback", false, http.StatusForbidden, "unauthorized-sa"},
		{"a ServiceAccount named provisioning in another namespace", "Bearer t", "system:serviceaccount:default:provisioning", false, http.StatusForbidden, "unauthorized-sa"},
		{"the provisioning service", provisioningBearer, orgintake.ProvisioningServiceAccount, false, http.StatusCreated, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newIntakeFixture(t)
			f.controllerRan(t, "zeta")
			f.core = fakek8s.NewSimpleClientset()
			installTokenReviewReactor(t, f.core, tc.reviewed)
			code, ans := f.call(t, tc.auth, intakeJSON(t, body), tc.cookie)
			if code != tc.want || (tc.code != "" && ans["error"] != tc.code) {
				t.Fatalf("%d %v, want %d %s", code, ans, tc.want, tc.code)
			}
			if want := map[bool]int{true: 1, false: 0}[code == http.StatusCreated]; f.orgCommits() != want {
				t.Fatalf("Organization commits = %d, want %d", f.orgCommits(), want)
			}
		})
	}
	// The allow-list is the one CallersEnv may widen, and only by name.
	f := newIntakeFixture(t)
	f.controllerRan(t, "zeta")
	f.core = fakek8s.NewSimpleClientset()
	installTokenReviewReactor(t, f.core, "system:serviceaccount:org-services:provisioning-next")
	f.env[orgintake.CallersEnv] = " system:serviceaccount:org-services:provisioning-next ,"
	if code, ans := f.call(t, provisioningBearer, intakeJSON(t, body), false); code != http.StatusCreated {
		t.Fatalf("a caller CallersEnv names: %d %v", code, ans)
	}
}

// TestInternalOrgCreate_EveryRegionOfAMultiRegionOrganization — on a
// Sovereign of two regions the route's initial Application is placed in both
// regions when its Blueprint defaults to a multi-region placement, and stays
// in the primary region when its Blueprint declares no topology, as the
// console's create places it.
func TestInternalOrgCreate_EveryRegionOfAMultiRegionOrganization(t *testing.T) {
	t.Setenv("SOVEREIGN_REGIONS", refTestRegionA+","+refTestRegionB)
	for _, multi := range []bool{true, false} {
		f := newIntakeFixture(t)
		cat := fakeBlueprintInCatalog("bp-wordpress-tenant", nil, false, []string{"active-passive", "singleton"})
		want := []string{refTestRegionA, refTestRegionB}
		if !multi {
			cat.byKey["bp-wordpress-tenant@1.0.0"] = &CatalogBlueprint{Name: "bp-wordpress-tenant", Version: "1.0.0", Raw: map[string]interface{}{"spec": map[string]interface{}{"version": "1.0.0"}}}
			want = want[:1]
		}
		f.h.SetCatalogClient(cat)
		f.controllerRan(t, "zeta")
		if code, ans := f.call(t, provisioningBearer, intakeJSON(t, order("zeta", "order-1", "xl")), false); code != http.StatusCreated {
			t.Fatalf("%d %v", code, ans)
		}
		rs, _, _ := unstructured.NestedStringSlice(f.app.fileOf(t, "zeta", "wordpress-tenant").Object, "spec", "placement", "regions")
		if sort.Strings(rs); !reflect.DeepEqual(rs, want) {
			t.Fatalf("a multi-region Blueprint %v: wordpress-tenant placed in %v, want %v", multi, rs, want)
		}
	}
}

// TestInternalOrgCreate_OneInstallPerProduct — one install per product,
// decided by this order's cart: the route commits no initial Application of a
// product the provisioning service names in installedByProvisioning (it
// installs that one itself) and commits every other one; the same order again
// commits nothing more.
func TestInternalOrgCreate_OneInstallPerProduct(t *testing.T) {
	cases := []struct {
		name string
		cart []any
		left string // the initial Application of the cart's product, "" for none
	}{
		{"a cart naming none of the five", []any{"umami", "ghost"}, ""},
		{"no cart", nil, ""},
		{"wordpress", []any{"wordpress", "umami"}, "wordpress-tenant"},
		{"stalwart-mail", []any{"stalwart-mail"}, "stalwart-tenant"},
		{"agenity", []any{"agenity"}, "agenity"},
		{"newapi", []any{"newapi"}, "newapi"},
		{"openclaw", []any{"openclaw"}, "openclaw"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newIntakeFixture(t)
			f.controllerRan(t, "zeta")
			body := order("zeta", "order-1", "m")
			if tc.cart != nil {
				body["installedByProvisioning"] = tc.cart
			}
			want := []any{}
			for _, n := range initialNames {
				if n != tc.left {
					want = append(want, n)
				}
			}
			code, ans := f.call(t, provisioningBearer, intakeJSON(t, body), false)
			apps, _ := ans["applications"].(map[string]any)
			_, _, err := f.app.Read(context.Background(), gitwrite.OrgIntent("zeta"), intent.TenantRepo("zeta"), intent.ApplicationPath(tc.left))
			if code != http.StatusCreated || !reflect.DeepEqual(apps["committed"], want) || f.appCommits("zeta") != len(want) || (tc.left != "" && err == nil) {
				t.Fatalf("%d %v; %d Application commits; want 201 committing %v and no file of %q", code, ans, f.appCommits("zeta"), want, tc.left)
			}
			if again, a2 := f.call(t, provisioningBearer, intakeJSON(t, body), false); again != http.StatusOK || f.appCommits("zeta") != len(want) || f.orgCommits() != 1 {
				t.Fatalf("the same order again: %d %v; %d Application, %d Organization commits", again, a2, f.appCommits("zeta"), f.orgCommits())
			}
		})
	}
}

// TestInternalOrgCreate_EveryProductOfTheCatalogueIsInTheTable — every app the
// catalogue seed marks deployable, and every app the provisioning service's
// writer renders, is an id of orgintake's table, so no real cart is refused;
// every initial Application of each plan is the product of exactly one id, so
// a cart naming it leaves exactly that one out.
func TestInternalOrgCreate_EveryProductOfTheCatalogueIsInTheTable(t *testing.T) {
	ids := literalKeys(t, "core/services/catalog/handlers/seed.go", "DeployableAppSlugs")
	ids = append(ids, literalKeys(t, "core/services/provisioning/gitops/apps.go", "KnownApps")...)
	ids = append(ids, literalKeys(t, "core/services/provisioning/gitops/helmrelease_apps.go", "helmReleaseAppSlugs")...)
	for _, id := range ids {
		if !slices.Contains(orgintake.Products(), id) {
			t.Errorf("the catalogue's %q is not in orgintake's table: a cart naming it is refused", id)
		}
	}
	for _, plan := range orgintake.Plans() {
		names, _ := orgintake.InitialApplicationsOf(plan)
		for _, n := range names {
			var of []string
			for _, id := range orgintake.Products() {
				if left, err := orgintake.RouteApplicationsOf(plan, []string{id}); err != nil || !slices.Contains(left, n) {
					of = append(of, id)
				}
			}
			if len(of) != 1 {
				t.Errorf("plan %s: the initial Application %s is the product of %v, want exactly one id", plan, n, of)
			}
		}
	}
}

// literalKeys are the string keys of the first map literal of the declaration
// name in the Go file path of the repository.
func literalKeys(t *testing.T, path, name string) []string {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), "../../../../../../"+path, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	done := false
	ast.Inspect(file, func(n ast.Node) bool {
		if fn, ok := n.(*ast.FuncDecl); ok && fn.Name.Name != name {
			return false
		}
		if vs, ok := n.(*ast.ValueSpec); ok && (len(vs.Names) != 1 || vs.Names[0].Name != name) {
			return false
		}
		lit, ok := n.(*ast.CompositeLit)
		if !ok || done {
			return !done
		}
		done = true
		for _, e := range lit.Elts {
			if kv, ok := e.(*ast.KeyValueExpr); ok {
				if s, ok := kv.Key.(*ast.BasicLit); ok && s.Kind == token.STRING {
					keys = append(keys, strings.Trim(s.Value, `"`))
				}
			}
		}
		return false
	})
	if len(keys) == 0 {
		t.Fatalf("%s: no map literal %s", path, name)
	}
	return keys
}

// eventOrder is a body whose commerce block has no orderID, sent for the
// tenant.created event eventID.
func eventOrder(slug, eventID string) map[string]any {
	b := order(slug, "", "m")
	delete(b["commerce"].(map[string]any), "orderID")
	b["eventID"] = eventID
	return b
}

// TestInternalOrgCreate_ACommerceBlockWithoutAnOrder — such a block is
// accepted as before CTL-205, written unchanged, once per event: the file
// keeps the event's id in the label openova.io/event-id.
func TestInternalOrgCreate_ACommerceBlockWithoutAnOrder(t *testing.T) {
	t.Run("no order: created, the block unchanged, the event in the file", func(t *testing.T) {
		f := newIntakeFixture(t)
		f.controllerRan(t, "zeta")
		body := eventOrder("zeta", "evt-1")
		if code, ans := f.call(t, provisioningBearer, intakeJSON(t, body), false); code != http.StatusCreated || ans["order"] != "event evt-1" || f.appCommits("zeta") != 5 {
			t.Fatalf("%d %v", code, ans)
		}
		file := f.org.orgFile(t, "zeta")
		if !reflect.DeepEqual(file.Object["spec"].(map[string]any)["commerce"], body["commerce"]) || file.GetLabels()["openova.io/event-id"] != "evt-1" {
			t.Fatalf("the Organization file = %v", file.Object)
		}
	})
	t.Run("the same event twice: one Organization, one commit", func(t *testing.T) {
		f := newIntakeFixture(t)
		f.controllerRan(t, "zeta")
		c1, _ := f.call(t, provisioningBearer, intakeJSON(t, eventOrder("zeta", "evt-1")), false)
		c2, a2 := f.call(t, provisioningBearer, intakeJSON(t, eventOrder("zeta", "evt-1")), false)
		if c1 != http.StatusCreated || c2 != http.StatusOK || a2["status"] != "already-accepted" || f.orgCommits() != 1 {
			t.Fatalf("%d then %d %v; %d Organization commits, want 201, 200 already-accepted, 1", c1, c2, a2, f.orgCommits())
		}
	})
	t.Run("another event, the same name: told it exists, never overwritten", func(t *testing.T) {
		f := newIntakeFixture(t)
		f.controllerRan(t, "zeta")
		_, _ = f.call(t, provisioningBearer, intakeJSON(t, eventOrder("zeta", "evt-1")), false)
		before := f.org.orgFile(t, "zeta")
		code, ans := f.call(t, provisioningBearer, intakeJSON(t, eventOrder("zeta", "evt-2")), false)
		if detail, _ := ans["detail"].(string); code != http.StatusConflict || ans["error"] != "organization-taken" || !strings.Contains(detail, "exists") ||
			f.orgCommits() != 1 || before == nil || !reflect.DeepEqual(f.org.orgFile(t, "zeta").Object, before.Object) {
			t.Fatalf("%d %v; %d Organization commits, want 409 organization-taken that says it exists, the file unchanged", code, ans, f.orgCommits())
		}
	})
}

// TestInstallInitialApplications_ThePlanPicksThem — the list of a plan is
// orgintake's one list; an unknown plan is refused and commits nothing.
func TestInstallInitialApplications_ThePlanPicksThem(t *testing.T) {
	for _, plan := range []string{"s", "m", "l", "xl"} {
		names, err := orgintake.InitialApplicationsOf(plan)
		route, rerr := orgintake.RouteApplicationsOf(plan, nil)
		if err != nil || !reflect.DeepEqual(names, initialNames) || rerr != nil || !reflect.DeepEqual(route, initialNames) {
			t.Fatalf("plan %s: %v %v; the route's %v %v", plan, names, err, route, rerr)
		}
	}
	f := newIntakeFixture(t)
	rec := d31TestRec()
	rec.Subdomain, rec.PlanSlug = "acme", "flexi"
	if _, err := f.h.InstallInitialApplications(context.Background(), rec, orgintake.InitialApplicationsOf); err == nil || f.appCommits("acme") != 0 {
		t.Fatalf("an unknown plan: err %v, %d commits", err, f.appCommits("acme"))
	}
	for name := range funnelApplicationFiles {
		if !strings.HasPrefix(name, "bp-") {
			t.Fatalf("overlay file %s", name)
		}
	}
	for _, n := range initialNames {
		if !funnelApplicationFiles["bp-"+n+".yaml"] {
			t.Fatalf("the initial Application %s has no overlay template", n)
		}
	}
	rec.PlanSlug = "s"
	apps, err := f.h.InstallInitialApplications(context.Background(), rec, orgintake.InitialApplicationsOf)
	if err != nil || !reflect.DeepEqual(apps.Committed, initialNames) || f.appCommits("acme") != 5 {
		t.Fatalf("plan s: %+v %v, %d commits", apps, err, f.appCommits("acme"))
	}
	if again, _ := f.h.InstallInitialApplications(context.Background(), rec, orgintake.InitialApplicationsOf); !reflect.DeepEqual(again.Present, initialNames) || f.appCommits("acme") != 5 {
		t.Fatalf("a second pass: %+v, %d commits", again, f.appCommits("acme"))
	}
}

// TestPipeline_ARecordWithoutACatalogPlanUsesTheFilesPlan — the console
// pipeline asks for the initial Applications of the plan its Organization
// file was written with: "s" for a record whose plan is empty or not of the
// catalog (organizationCR), never refused as an unknown plan, so the record
// is not held for ever.
func TestPipeline_ARecordWithoutACatalogPlanUsesTheFilesPlan(t *testing.T) {
	for _, plan := range []string{"", "flexi"} {
		h, _ := newOrgPipelineHandlerWithCRs(t, orgCRHostNsReady("acme"))
		rec := store.OrganizationProvisionRecord{OrganizationID: "t-acme", Subdomain: "acme", AdminEmail: "a@acme.test",
			DomainMode: store.OrganizationDomainFreeSubdomain, OTECHFQDN: "otech.example", TenantNamespace: "acme",
			State: store.STSTenantRegistered, PlanSlug: plan}
		if err := h.orgTenantDeps.Store.Save(&rec); err != nil {
			t.Fatal(err)
		}
		if got := h.runOrganizationPipeline(context.Background(), rec); got.State != store.STSDone {
			t.Fatalf("plan %q: state %q, want done", plan, got.State)
		}
	}
}

// TestPipeline_CommitsTheInitialApplicationsOfThePlan — the console door
// commits the initial Applications through the same function as the
// storefront's route, once the Organization's boundary is Ready, and only
// then reports done; with TENANT_GITOPS_PER_ORG=true it commits none.
func TestPipeline_CommitsTheInitialApplicationsOfThePlan(t *testing.T) {
	for _, perOrg := range []string{"", "true"} {
		t.Setenv("TENANT_GITOPS_PER_ORG", perOrg)
		f := newIntakeFixture(t)
		orgStore, err := store.NewOrganizationProvisionStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		f.h.SetOrganizationDeps(OrganizationDeps{Store: orgStore, GitOps: DefaultOrganizationGitOpsWriter{}, OTECHFQDN: "t01.omani.works"})
		f.h.SetSovereignDepsFactory(func() (*sovereignDeps, error) { return &sovereignDeps{dyn: f.dyn}, nil })
		rec := store.OrganizationProvisionRecord{OrganizationID: "t-acme", Subdomain: "acme", ParentDomain: "omani.homes", AdminEmail: "a@acme.test",
			DomainMode: store.OrganizationDomainFreeSubdomain, OTECHFQDN: "t01.omani.works", TenantNamespace: "acme",
			State: store.STSTenantRegistered, PlanSlug: "m"}
		if err := orgStore.Save(&rec); err != nil {
			t.Fatal(err)
		}
		want := map[string]int{"": 5, "true": 0}[perOrg]
		if got := f.h.runOrganizationPipeline(context.Background(), rec); got.State != store.STSDone || f.appCommits("acme") != want {
			t.Fatalf("TENANT_GITOPS_PER_ORG=%q: state %q, %d Application commits, want done and %d", perOrg, got.State, f.appCommits("acme"), want)
		}
	}
}

// TestPipeline_HoldsWhileAnInitialApplicationWaits — a Ready boundary whose
// Organization has no Environment and no namespace yet: the initial
// Applications wait, nothing is committed, and the record is not done.
func TestPipeline_HoldsWhileAnInitialApplicationWaits(t *testing.T) {
	f := newIntakeFixture(t)
	orgStore, err := store.NewOrganizationProvisionStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f.h.SetOrganizationDeps(OrganizationDeps{Store: orgStore, GitOps: DefaultOrganizationGitOpsWriter{}, OTECHFQDN: "t01.omani.works"})
	f.h.SetSovereignDepsFactory(func() (*sovereignDeps, error) { return &sovereignDeps{dyn: f.dyn}, nil })
	if _, err := f.dyn.Resource(organizationGVR()).Create(context.Background(), refTestOrganization("beta"), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	rec := store.OrganizationProvisionRecord{OrganizationID: "t-beta", Subdomain: "beta", ParentDomain: "omani.homes", AdminEmail: "a@beta.test",
		DomainMode: store.OrganizationDomainFreeSubdomain, OTECHFQDN: "t01.omani.works", TenantNamespace: "beta",
		State: store.STSTenantRegistered, PlanSlug: "s"}
	if err := orgStore.Save(&rec); err != nil {
		t.Fatal(err)
	}
	if got := f.h.runOrganizationPipeline(context.Background(), rec); got.State == store.STSDone || f.appCommits("beta") != 0 {
		t.Fatalf("state %q with %d Application commits; want held, none committed", got.State, f.appCommits("beta"))
	}
}

// TestPipeline_HoldsWhenTheInitialApplicationsFail — an error of the
// commit of the initial Applications (here no cluster client) holds the
// record; only a GitOps writer that renders no overlay (a test double)
// counts as done.
func TestPipeline_HoldsWhenTheInitialApplicationsFail(t *testing.T) {
	h, _ := newOrgPipelineHandlerWithCRs(t, orgCRHostNsReady("acme"))
	h.orgTenantDeps.GitOps = DefaultOrganizationGitOpsWriter{}
	h.SetEndpointPrecheckDeps(EndpointPrecheckDeps{DynamicClient: func() (dynamic.Interface, error) { return nil, errors.New("no cluster client") }})
	rec := store.OrganizationProvisionRecord{OrganizationID: "t-acme", Subdomain: "acme", AdminEmail: "a@acme.test",
		DomainMode: store.OrganizationDomainFreeSubdomain, OTECHFQDN: "otech.example", TenantNamespace: "acme",
		State: store.STSTenantRegistered, PlanSlug: "m"}
	if err := h.orgTenantDeps.Store.Save(&rec); err != nil {
		t.Fatal(err)
	}
	if got := h.runOrganizationPipeline(context.Background(), rec); got.State == store.STSDone {
		t.Fatal("the record is done though its initial Applications failed")
	}
}
