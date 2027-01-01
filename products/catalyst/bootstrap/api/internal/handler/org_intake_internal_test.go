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

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes"
	fakek8s "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/orgintake"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/sacaller/sacallertest"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// initialBlueprints are the Blueprints of the plans' initial Applications.
var initialBlueprints = []string{"bp-agenity", "bp-stalwart-tenant", "bp-wordpress-tenant"}

// initialNames are the Applications every plan names (orgintake's list). An
// Organization runs no gateway or proxy shell of its own (AIP-181).
var initialNames = []string{"agenity", "stalwart-tenant", "wordpress-tenant"}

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

// intakeGit is the Git server of the removal and of an order's name: the fleet
// repository of the Organization sim and the Organizations' own repositories
// of the Application sim.
type intakeGit struct {
	sectionsSim
	app *fluxSim
}

func (g intakeGit) of(r gitwrite.Repo) gitwrite.Writer {
	if r == intent.OfferRepo {
		return g.sectionsSim
	}
	return g.app
}

func (g intakeGit) Commit(ctx context.Context, c gitwrite.Change) (gitwrite.Result, error) {
	return g.of(c.Repo).Commit(ctx, c)
}

func (g intakeGit) Read(ctx context.Context, s gitwrite.Scope, r gitwrite.Repo, p string) ([]byte, string, error) {
	return g.of(r).Read(ctx, s, r, p)
}

func (g intakeGit) List(ctx context.Context, s gitwrite.Scope, r gitwrite.Repo, dir string) ([]gitwrite.Entry, error) {
	return g.of(r).List(ctx, s, r, dir)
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
	installTokenReviewReactor(t, f.core, orgintake.ProvisioningServiceAccount, orgintake.Audience)
	orgs := func(ctx context.Context) (intent.Deps, error) {
		d, err := f.org.deps(ctx)
		d.Git = intakeGit{sectionsSim: sectionsSim{orgFluxSim: f.org}, app: f.app}
		d.Cache = nsCache{ObjectCache: d.Cache, cluster: dyn}
		return d, err
	}
	f.rt = orgintake.New(silentLogger(), func() (kubernetes.Interface, error) { return f.core, nil }, orgs,
		h.InstallInitialApplications, h.appIntent, func(k string) string { return f.env[k] })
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

// TestInternalOrganizationRoutes_TakeTheirOwnToken: each storefront route
// takes a token made for these routes and refuses one made for another
// service. An accepted caller with an empty order or name gets the route's
// next refusal.
func TestInternalOrganizationRoutes_TakeTheirOwnToken(t *testing.T) {
	for _, route := range []struct {
		name, method string
		handle       func(*orgintake.Route) http.HandlerFunc
	}{
		{"create", http.MethodPost, func(r *orgintake.Route) http.HandlerFunc { return r.HandleCreate }},
		{"applications", http.MethodPost, func(r *orgintake.Route) http.HandlerFunc { return r.HandleApplications }},
		{"uninstall", http.MethodDelete, func(r *orgintake.Route) http.HandlerFunc { return r.HandleApplications }},
		{"delete", http.MethodDelete, func(r *orgintake.Route) http.HandlerFunc { return r.HandleDelete }},
	} {
		t.Run(route.name, func(t *testing.T) {
			sacallertest.RouteTakesItsOwnToken(t, orgintake.ProvisioningServiceAccount, orgintake.Audience,
				http.StatusUnprocessableEntity, http.StatusBadGateway, func(t *testing.T, review clienttesting.ReactionFunc) int {
					f := newIntakeFixture(t)
					f.core = fakek8s.NewSimpleClientset()
					f.core.PrependReactor("create", "tokenreviews", review)
					req := httptest.NewRequest(route.method, "/api/v1/internal/organizations", strings.NewReader("{}"))
					req.Header.Set("Authorization", provisioningBearer)
					rec := httptest.NewRecorder()
					route.handle(f.rt)(rec, req)
					return rec.Code
				})
		})
	}
}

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
	foreign := order("zeta", "order-1", "m")
	foreign["tenantID"] = "tenant-of-somebody-else"
	cases := []struct {
		name  string
		steps []step
	}{
		{"a new order: the Organization and its three initial Applications (no cart)", []step{
			{order("zeta", "order-1", "m"), true, http.StatusCreated, "accepted", 1, 3, 3, 0},
		}},
		{"the same order twice: one Organization, no second commit, already-accepted", []step{
			{order("zeta", "order-1", "m"), true, http.StatusCreated, "accepted", 1, 3, 3, 0},
			{order("zeta", "order-1", "m"), false, http.StatusOK, "already-accepted", 1, 3, 0, 0},
		}},
		{"two orders for one name: the first wins, the second is told", []step{
			{order("zeta", "order-1", "m"), true, http.StatusCreated, "accepted", 1, 3, 3, 0},
			{order("zeta", "order-2", "m"), false, http.StatusConflict, "organization-taken", 1, 3, 0, 0},
		}},
		{"the same order with another tenant id is not a repeat", []step{
			{order("zeta", "order-1", "m"), true, http.StatusCreated, "accepted", 1, 3, 3, 0},
			{foreign, false, http.StatusConflict, "not-the-organization", 1, 3, 0, 0},
		}},
		{"the second order first in its own name, after the first was half done", []step{
			{order("zeta", "order-1", "m"), false, http.StatusAccepted, "accepted", 1, 0, 0, 3},
			{order("zeta", "order-2", "l"), false, http.StatusConflict, "organization-taken", 1, 0, 0, 0},
		}},
		{"half way (file committed, namespace not there) is repaired by the same call", []step{
			{order("zeta", "order-1", "s"), false, http.StatusAccepted, "accepted", 1, 0, 0, 3},
			{order("zeta", "order-1", "s"), true, http.StatusOK, "already-accepted", 1, 3, 3, 0},
			{order("zeta", "order-1", "s"), false, http.StatusOK, "already-accepted", 1, 3, 0, 0},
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

// TestInternalOrgCreate_APlacedOrderIsCreatedWithItsNameAsTyped: an order that
// comes in creates its Organization, with the name and the address it carries.
func TestInternalOrgCreate_APlacedOrderIsCreatedWithItsNameAsTyped(t *testing.T) {
	for _, tc := range []struct{ name, address string }{
		{"Acme & Co", "owner@zeta.example"},
		{"Zeta $(x)", "owner@zeta.example"},
		{"Zeta\nBau", "owner@zeta.example"},
		{"Zeta", "\u00f6@zeta.example"},
		{"Zeta", "a&b'c=d{e}@zeta.example"},
		{"Zeta", "owner@b\u00fccher.example"},
	} {
		f := newIntakeFixture(t)
		f.controllerRan(t, "zeta")
		body := order("zeta", "order-1", "m")
		body["displayName"], body["ownerEmail"] = tc.name, tc.address
		code, ans := f.call(t, provisioningBearer, intakeJSON(t, body), false)
		if code != http.StatusCreated || f.orgCommits() != 1 {
			t.Errorf("%q, %q: %d %v, %d Organization commits; want 201 and one commit", tc.name, tc.address, code, ans, f.orgCommits())
			continue
		}
		spec := f.org.orgFile(t, "zeta").Object["spec"].(map[string]any)
		owner := spec["owners"].([]any)[0].(map[string]any)
		if spec["displayName"] != tc.name || owner["email"] != tc.address {
			t.Errorf("the file holds %q and %q, want %q and %q", spec["displayName"], owner["email"], tc.name, tc.address)
		}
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
		{"a slug that fails the rule", `{"slug":"1zeta","ownerEmail":"o@z.example","planSlug":"m","tenantID":"t"}`, "invalid-slug", http.StatusUnprocessableEntity},
		{"a slug the platform keeps for its sign-in, sovereign", `{"slug":"sovereign","ownerEmail":"o@z.example","planSlug":"m","tenantID":"t"}`, "slug-taken", http.StatusUnprocessableEntity},
		{"a slug the platform keeps for its sign-in, master", `{"slug":"master","ownerEmail":"o@z.example","planSlug":"m","tenantID":"t"}`, "slug-taken", http.StatusUnprocessableEntity},
		{"a slug the platform keeps for its sign-in, catalyst", `{"slug":"catalyst","ownerEmail":"o@z.example","planSlug":"m","tenantID":"t"}`, "slug-taken", http.StatusUnprocessableEntity},
		{"a slug the platform keeps for its sign-in, openova", `{"slug":"openova","ownerEmail":"o@z.example","planSlug":"m","tenantID":"t"}`, "slug-taken", http.StatusUnprocessableEntity},
		{"a slug that is the Sovereign's name", `{"slug":"otech","ownerEmail":"o@z.example","planSlug":"m","tenantID":"t"}`, "schema-invalid", http.StatusUnprocessableEntity},
		{"a slug that names a host of the platform", `{"slug":"registry","ownerEmail":"o@z.example","planSlug":"m","tenantID":"t"}`, "schema-invalid", http.StatusUnprocessableEntity},
		{"no owner", `{"slug":"zeta","planSlug":"m","tenantID":"t"}`, "invalid-owner-email", http.StatusUnprocessableEntity},
		{"an owner the identity server refuses", `{"slug":"zeta","ownerEmail":"o@\u0634a.example","planSlug":"m","tenantID":"t"}`, "invalid-owner-email", http.StatusUnprocessableEntity},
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
			installTokenReviewReactor(t, f.core, tc.reviewed, orgintake.Audience)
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
	installTokenReviewReactor(t, f.core, "system:serviceaccount:org-services:provisioning-next", orgintake.Audience)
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

// TestInternalOrgCreate_EveryOrderGetsAllInitialApplications — the route
// commits every initial Application of the plan whatever the order's cart:
// the provisioning service installs nothing itself. The field that once
// named its own installs (installedByProvisioning) is the tolerant reader's:
// an old provisioning service (bp-catalyst-platform 1.4.2690 and earlier)
// still sends it during the roll, so it is accepted and never read, whatever
// it holds. The field goes in the release after the first one carrying
// CTL-207; this test then asserts the refusal again.
func TestInternalOrgCreate_EveryOrderGetsAllInitialApplications(t *testing.T) {
	want := []any{"agenity", "stalwart-tenant", "wordpress-tenant"}
	olds := map[string]any{
		"none":                  nil,
		"wordpress":             []any{"wordpress"},
		"every product":         []any{"wordpress", "openclaw", "stalwart-mail", "agenity", "newapi"},
		"an unknown product":    []any{"wordpress", "no-such-app"},
		"not a list":            "wordpress",
		"an empty list":         []any{},
		"an object, never read": map[string]any{"wordpress": true},
	}
	for name, field := range olds {
		t.Run(name, func(t *testing.T) {
			f := newIntakeFixture(t)
			f.controllerRan(t, "zeta")
			body := order("zeta", "order-1", "m")
			if name != "none" {
				body["installedByProvisioning"] = field
			}
			code, ans := f.call(t, provisioningBearer, intakeJSON(t, body), false)
			apps, _ := ans["applications"].(map[string]any)
			if code != http.StatusCreated || !reflect.DeepEqual(apps["committed"], want) || f.appCommits("zeta") != len(want) || f.orgCommits() != 1 {
				t.Fatalf("installedByProvisioning %v: %d %v; %d Organization and %d Application commits; want 201 committing %v", field, code, ans, f.orgCommits(), f.appCommits("zeta"), want)
			}
		})
	}
}

// TestInternalOrgCreate_EveryProductOfTheCatalogueIsInTheTable — every app the
// catalogue seed marks deployable is an id of orgintake's table, so no day-2
// change of a real product is refused as unknown to the catalogue; every
// initial Application of each plan is the Application of exactly one product.
func TestInternalOrgCreate_EveryProductOfTheCatalogueIsInTheTable(t *testing.T) {
	ids := literalKeys(t, "core/services/catalog/handlers/seed.go", "DeployableAppSlugs")
	if len(ids) == 0 {
		t.Fatal("the catalogue seed lists no deployable app: the test reads nothing")
	}
	for _, id := range ids {
		if !slices.Contains(orgintake.Catalogue(), id) {
			t.Errorf("the catalogue's %q is not in orgintake's table", id)
		}
	}
	for _, plan := range orgintake.Plans() {
		names, _ := orgintake.InitialApplicationsOf(plan)
		for _, n := range names {
			var of []string
			for _, id := range orgintake.Catalogue() {
				if app, err := orgintake.ApplicationOf(id); err == nil && app == n {
					of = append(of, id)
				}
			}
			if len(of) != 1 {
				t.Errorf("plan %s: the initial Application %s is the Application of %v, want exactly one product", plan, n, of)
			}
		}
	}
}

// day2 serves a day-2 change of product in Organization slug, with the id
// order gives it, through the routes as cmd/api registers them.
func (f *intakeFixture) day2(t *testing.T, method, slug, product, auth string, body []byte) (int, map[string]any) {
	t.Helper()
	return f.day2As(t, method, slug, "tenant-"+slug, product, auth, body)
}

// day2As is day2 with the given id; an empty id is not sent.
func (f *intakeFixture) day2As(t *testing.T, method, slug, id, product, auth string, body []byte) (int, map[string]any) {
	t.Helper()
	r := chi.NewRouter()
	r.Post("/api/v1/internal/organizations/{id}/applications", f.rt.HandleApplications)
	r.Put("/api/v1/internal/organizations/{id}/applications", f.rt.HandleApplications)
	r.Delete("/api/v1/internal/organizations/{id}/applications/{product}", f.rt.HandleApplications)
	path := "/api/v1/internal/organizations/" + slug + "/applications"
	if method == http.MethodDelete {
		path += "/" + product
	} else if body == nil {
		body = intakeJSON(t, map[string]any{"product": product})
	}
	req := httptest.NewRequest(method, path+tenantQuery(id), bytes.NewReader(body))
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	out := map[string]any{}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("the answer is not JSON: %q", rec.Body.String())
	}
	return rec.Code, out
}

// TestInternalOrgApplications_OneApplicationPerProduct — per product of the
// storefront that has an Application (a wordpress order gets
// wordpress-tenant, a stalwart-mail order stalwart-tenant): a day-2 install
// of a product the Organization already runs commits nothing (200 present);
// an uninstall deletes the Application's file (202) and a second one finds
// nothing (200 absent); an install then commits the file once (201) and an
// install again nothing more (200 present).
func TestInternalOrgApplications_OneApplicationPerProduct(t *testing.T) {
	for product, app := range map[string]string{"wordpress": "wordpress-tenant", "stalwart-mail": "stalwart-tenant",
		"agenity": "agenity"} {
		t.Run(product, func(t *testing.T) {
			f := newIntakeFixture(t)
			f.controllerRan(t, "zeta")
			if code, ans := f.call(t, provisioningBearer, intakeJSON(t, order("zeta", "order-1", "m")), false); code != http.StatusCreated {
				t.Fatalf("the order: %d %v", code, ans)
			}
			fileThere := func() bool {
				_, _, err := f.app.Read(context.Background(), gitwrite.OrgIntent("zeta"), intent.TenantRepo("zeta"), intent.ApplicationPath(app))
				return err == nil
			}
			n := f.appCommits("zeta")
			for i, s := range []struct {
				method  string
				code    int
				status  string
				commits int
				file    bool
			}{
				{http.MethodPost, http.StatusOK, "present", 0, true},
				{http.MethodDelete, http.StatusAccepted, "", 1, false},
				{http.MethodDelete, http.StatusOK, "absent", 0, false},
				{http.MethodPost, http.StatusCreated, "committed", 1, true},
				{http.MethodPost, http.StatusOK, "present", 0, true},
			} {
				code, ans := f.day2(t, s.method, "zeta", product, provisioningBearer, nil)
				got := f.appCommits("zeta") - n
				if code != s.code || (s.status != "" && ans["status"] != s.status) || got != s.commits || fileThere() != s.file {
					t.Fatalf("step %d, %s %s: %d %v, %d commits, file there %v; want %d %q, %d commits, file there %v",
						i, s.method, product, code, ans, got, fileThere(), s.code, s.status, s.commits, s.file)
				}
				n += got
			}
		})
	}
}

// TestInternalOrgApplications_AnotherRecordsOrganizationStays — an install and
// an uninstall that name the id of another record than the one that made the
// Organization are 409 and commit nothing; with the id of its own record both
// do their work.
func TestInternalOrgApplications_AnotherRecordsOrganizationStays(t *testing.T) {
	f := newIntakeFixture(t)
	f.controllerRan(t, "zeta")
	if code, ans := f.call(t, provisioningBearer, intakeJSON(t, order("zeta", "order-1", "m")), false); code != http.StatusCreated {
		t.Fatalf("the order: %d %v", code, ans)
	}
	n := f.appCommits("zeta")
	for _, s := range []struct {
		method, tenant string
		code           int
		refusal        string
		commits        int
	}{
		{http.MethodDelete, "tenant-before", http.StatusConflict, "organization-of-another-record", 0},
		{http.MethodDelete, "tenant-zeta", http.StatusAccepted, "", 1},
		{http.MethodPost, "tenant-before", http.StatusConflict, "organization-of-another-record", 0},
		{http.MethodPost, "tenant-zeta", http.StatusCreated, "", 1},
	} {
		code, ans := f.day2As(t, s.method, "zeta", s.tenant, "wordpress", provisioningBearer, nil)
		got, _ := ans["error"].(string)
		if commits := f.appCommits("zeta") - n; code != s.code || got != s.refusal || commits != s.commits {
			t.Fatalf("%s with the id %s: %d %v, %d commits; want %d %q and %d", s.method, s.tenant, code, ans, commits, s.code, s.refusal, s.commits)
		}
		n += s.commits
	}
}

// TestInternalOrgApplications_Refusals — what the day-2 route refuses, each
// with its code and nothing committed.
func TestInternalOrgApplications_Refusals(t *testing.T) {
	f := newIntakeFixture(t)
	f.controllerRan(t, "zeta")
	if code, ans := f.call(t, provisioningBearer, intakeJSON(t, order("zeta", "order-1", "m")), false); code != http.StatusCreated {
		t.Fatalf("the order: %d %v", code, ans)
	}
	n := f.appCommits("zeta")
	for _, c := range []struct {
		name, method, slug, product, auth string
		body                              []byte
		code                              string
		want                              int
	}{
		{"a product without an Application", http.MethodPost, "zeta", "ghost", provisioningBearer, nil, "unknown-product", http.StatusUnprocessableEntity},
		// AIP-181: an Organization runs no gateway and no proxy shell of its own;
		// both are retiring, so an install is refused with the sentence.
		{"an install of the per-Organization gateway", http.MethodPost, "zeta", "newapi", provisioningBearer, nil, "retired-product", http.StatusUnprocessableEntity},
		{"an install of the per-Organization proxy shell", http.MethodPost, "zeta", "openclaw", provisioningBearer, nil, "retired-product", http.StatusUnprocessableEntity},
		{"an uninstall of a product not in the catalogue", http.MethodDelete, "zeta", "no-such-app", provisioningBearer, nil, "unknown-product", http.StatusUnprocessableEntity},
		{"no product", http.MethodPost, "zeta", "", provisioningBearer, nil, "unknown-product", http.StatusUnprocessableEntity},
		{"an Organization that has no file", http.MethodPost, "omega", "wordpress", provisioningBearer, nil, "no-organization", http.StatusNotFound},
		{"an uninstall in an Organization that has no file", http.MethodDelete, "omega", "wordpress", provisioningBearer, nil, "no-organization", http.StatusNotFound},
		{"a slug that fails the rule", http.MethodPost, "1zeta", "wordpress", provisioningBearer, nil, "invalid-slug", http.StatusUnprocessableEntity},
		{"an unknown field", http.MethodPost, "zeta", "", provisioningBearer, []byte(`{"product":"wordpress","plan":"m"}`), "invalid-body", http.StatusBadRequest},
		{"no bearer", http.MethodPost, "zeta", "wordpress", "", nil, "missing-bearer", http.StatusUnauthorized},
		{"another method", http.MethodPut, "zeta", "wordpress", provisioningBearer, nil, "method-not-allowed", http.StatusMethodNotAllowed},
	} {
		if code, ans := f.day2(t, c.method, c.slug, c.product, c.auth, c.body); code != c.want || ans["error"] != c.code || f.appCommits("zeta") != n {
			t.Errorf("%s: %d %v, %d commits; want %d %s and none", c.name, code, ans, f.appCommits("zeta")-n, c.want, c.code)
		}
	}
}

// TestInternalOrgApplications_RetiringProducts — the gateway and the proxy
// shell are retiring (AIP-181): an install answers 422 with the sentence and
// commits nothing; an uninstall is accepted and does what any uninstall does
// (here the Organization runs neither, so it answers 200 "absent").
func TestInternalOrgApplications_RetiringProducts(t *testing.T) {
	f := newIntakeFixture(t)
	f.controllerRan(t, "zeta")
	if code, ans := f.call(t, provisioningBearer, intakeJSON(t, order("zeta", "order-1", "m")), false); code != http.StatusCreated {
		t.Fatalf("the order: %d %v", code, ans)
	}
	for _, product := range []string{"newapi", "openclaw"} {
		n := f.appCommits("zeta")
		code, ans := f.day2(t, http.MethodPost, "zeta", product, provisioningBearer, nil)
		detail, _ := ans["detail"].(string)
		if code != http.StatusUnprocessableEntity || ans["error"] != "retired-product" || !strings.Contains(detail, intent.RetiredSentence) || f.appCommits("zeta") != n {
			t.Errorf("install %s: %d %v, %d commits; want 422 retired-product with the sentence and none", product, code, ans, f.appCommits("zeta")-n)
		}
		if code, ans := f.day2(t, http.MethodDelete, "zeta", product, provisioningBearer, nil); code != http.StatusOK || ans["status"] != "absent" {
			t.Errorf("uninstall %s: %d %v; want 200 absent", product, code, ans)
		}
	}
}

// TestInternalOrgApplications_UninstallOfALiveApplication — an uninstall of
// an Application the platform owns is refused (409 platform-owned): nothing is
// committed and the object stays. An Application that runs without a file is
// adopted and removed (202): Flux prunes the object and no file is left.
func TestInternalOrgApplications_UninstallOfALiveApplication(t *testing.T) {
	f := newIntakeFixture(t)
	f.controllerRan(t, "zeta")
	if code, ans := f.call(t, provisioningBearer, intakeJSON(t, order("zeta", "order-1", "m")), false); code != http.StatusCreated {
		t.Fatalf("the order: %d %v", code, ans)
	}
	ctx := context.Background()
	apps := f.dyn.Resource(ApplicationGVR()).Namespace("zeta")
	live, err := apps.Get(ctx, "agenity", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("the order did not apply the Application agenity: %v", err)
	}
	copyOf := func(owned bool) *unstructured.Unstructured {
		o := live.DeepCopy()
		o.SetResourceVersion("")
		o.SetUID("")
		labels := map[string]string{}
		for k, v := range o.GetLabels() {
			labels[k] = v
		}
		delete(labels, "apps.openova.io/bootstrap-owned")
		if owned {
			labels["apps.openova.io/bootstrap-owned"] = "true"
		}
		o.SetLabels(labels)
		return o
	}
	fileThere := func() bool {
		_, _, err := f.app.Read(ctx, gitwrite.OrgIntent("zeta"), intent.TenantRepo("zeta"), intent.ApplicationPath("agenity"))
		return err == nil
	}
	if code, ans := f.day2(t, http.MethodDelete, "zeta", "agenity", provisioningBearer, nil); code != http.StatusAccepted {
		t.Fatalf("the uninstall of the order's agenity: %d %v", code, ans)
	}
	if _, err := apps.Get(ctx, "agenity", metav1.GetOptions{}); !apierrors.IsNotFound(err) || fileThere() {
		t.Fatalf("after the uninstall the object is still there (%v) or the file (%v)", err, fileThere())
	}

	if _, err := apps.Create(ctx, copyOf(true), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	n := f.appCommits("zeta")
	if code, ans := f.day2(t, http.MethodDelete, "zeta", "agenity", provisioningBearer, nil); code != http.StatusConflict || ans["error"] != "platform-owned" || f.appCommits("zeta") != n {
		t.Fatalf("the uninstall of the platform's agenity: %d %v, %d commits; want 409 platform-owned and none", code, ans, f.appCommits("zeta")-n)
	}
	if _, err := apps.Get(ctx, "agenity", metav1.GetOptions{}); err != nil || fileThere() {
		t.Fatalf("the platform's agenity was touched: %v, file there %v", err, fileThere())
	}

	if err := apps.Delete(ctx, "agenity", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := apps.Create(ctx, copyOf(false), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if code, ans := f.day2(t, http.MethodDelete, "zeta", "agenity", provisioningBearer, nil); code != http.StatusAccepted || f.appCommits("zeta") == n {
		t.Fatalf("the uninstall of an agenity without a file: %d %v, %d commits; want 202 and a commit", code, ans, f.appCommits("zeta")-n)
	}
	if _, err := apps.Get(ctx, "agenity", metav1.GetOptions{}); !apierrors.IsNotFound(err) || fileThere() {
		t.Fatalf("the agenity without a file is still there (%v) or a file was left (%v)", err, fileThere())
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

// TestInternalOrgCreate_ACorrectedAddressFinishesAStoredOrder — the file of an
// order accepted before the rule holds an owner address the identity server
// refuses. The same order with the corrected address puts it into the file; an
// address the identity server takes is never replaced, and another order never
// touches the file.
func TestInternalOrgCreate_ACorrectedAddressFinishesAStoredOrder(t *testing.T) {
	const refused, corrected = "owner@\u0634a.example", "owner@correct.example"
	for _, tc := range []struct {
		name          string
		first, second map[string]any
		tenant        string
		stored        string
		want          int
		owner         string
	}{
		{"the same order", order("zeta", "order-1", "m"), order("zeta", "order-1", "m"), "", refused, http.StatusCreated, corrected},
		{"the same tenant in a new event", eventOrder("zeta", "evt-1"), eventOrder("zeta", "evt-2"), "", refused, http.StatusCreated, corrected},
		{"another order", order("zeta", "order-1", "m"), order("zeta", "order-2", "m"), "", refused, http.StatusConflict, refused},
		{"the same order of another tenant", order("zeta", "order-1", "m"), order("zeta", "order-1", "m"), "tenant-other", refused, http.StatusConflict, refused},
		{"another tenant in another event", eventOrder("zeta", "evt-1"), eventOrder("zeta", "evt-2"), "tenant-other", refused, http.StatusConflict, refused},
		{"an address that is in order", order("zeta", "order-1", "m"), order("zeta", "order-1", "m"), "", "first@zeta.example", http.StatusOK, "first@zeta.example"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newIntakeFixture(t)
			f.controllerRan(t, "zeta")
			if code, ans := f.call(t, provisioningBearer, intakeJSON(t, tc.first), false); code != http.StatusCreated {
				t.Fatalf("the first call: %d %v", code, ans)
			}
			d, err := f.org.deps(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := intent.UpdateOrganization(context.Background(), d, "zeta", "", func(org *unstructured.Unstructured) error {
				return unstructured.SetNestedSlice(org.Object, []any{map[string]any{"email": tc.stored, "role": "owner"}}, "spec", "owners")
			}, gitwrite.Identity{}, gitwrite.ViaEvent); err != nil {
				t.Fatal(err)
			}
			tc.second["ownerEmail"] = corrected
			if tc.tenant != "" {
				tc.second["tenantID"] = tc.tenant
			}
			code, ans := f.call(t, provisioningBearer, intakeJSON(t, tc.second), false)
			if code != tc.want {
				t.Fatalf("the corrected call: %d %v, want %d", code, ans, tc.want)
			}
			owner := func() any {
				return f.org.orgFile(t, "zeta").Object["spec"].(map[string]any)["owners"].([]any)[0].(map[string]any)["email"]
			}
			if owner() != tc.owner {
				t.Fatalf("the file names %q, want %q", owner(), tc.owner)
			}
			if tc.want != http.StatusCreated {
				return
			}
			commits := f.orgCommits()
			if code, ans := f.call(t, provisioningBearer, intakeJSON(t, tc.second), false); code != http.StatusOK || f.orgCommits() != commits {
				t.Fatalf("the repeat: %d %v with %d new commits, want 200 and none", code, ans, f.orgCommits()-commits)
			}
		})
	}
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
// accepted as before CTL-205, written unchanged, once per Organization: the file
// keeps the event's id in the label openova.io/event-id.
func TestInternalOrgCreate_ACommerceBlockWithoutAnOrder(t *testing.T) {
	t.Run("no order: created, the block unchanged, the event in the file", func(t *testing.T) {
		f := newIntakeFixture(t)
		f.controllerRan(t, "zeta")
		body := eventOrder("zeta", "evt-1")
		if code, ans := f.call(t, provisioningBearer, intakeJSON(t, body), false); code != http.StatusCreated || ans["order"] != "event evt-1" || f.appCommits("zeta") != len(initialNames) {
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
	t.Run("a new launch of the same Organization, an event of its own: accepted, the file unchanged", func(t *testing.T) {
		for name, held := range map[string]map[string]any{"without an order": eventOrder("zeta", "evt-1"), "with one": order("zeta", "order-1", "m")} {
			f := newIntakeFixture(t)
			f.controllerRan(t, "zeta")
			_, first := f.call(t, provisioningBearer, intakeJSON(t, held), false)
			before := f.org.orgFile(t, "zeta")
			code, ans := f.call(t, provisioningBearer, intakeJSON(t, eventOrder("zeta", "evt-2")), false)
			if code != http.StatusOK || ans["status"] != "already-accepted" || ans["order"] != first["order"] ||
				f.orgCommits() != 1 || !reflect.DeepEqual(f.org.orgFile(t, "zeta").Object, before.Object) {
				t.Errorf("first launched %s: %d %v; %d Organization commits, want 200 already-accepted for %v, the file unchanged", name, code, ans, f.orgCommits(), first["order"])
			}
		}
	})
	t.Run("another Organization, the same name: told it exists, never overwritten", func(t *testing.T) {
		f := newIntakeFixture(t)
		f.controllerRan(t, "zeta")
		_, _ = f.call(t, provisioningBearer, intakeJSON(t, eventOrder("zeta", "evt-1")), false)
		before := f.org.orgFile(t, "zeta")
		other := eventOrder("zeta", "evt-2")
		other["tenantID"] = "tenant-other"
		code, ans := f.call(t, provisioningBearer, intakeJSON(t, other), false)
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
		if err != nil || !reflect.DeepEqual(names, initialNames) {
			t.Fatalf("plan %s: %v %v", plan, names, err)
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
	if len(funnelApplicationFiles) != len(initialNames) {
		t.Fatalf("the funnel installs %d Applications %v, want exactly the initial ones %v", len(funnelApplicationFiles), funnelApplicationFiles, initialNames)
	}
	rec.PlanSlug = "s"
	apps, err := f.h.InstallInitialApplications(context.Background(), rec, orgintake.InitialApplicationsOf)
	if err != nil || !reflect.DeepEqual(apps.Committed, initialNames) || f.appCommits("acme") != len(initialNames) {
		t.Fatalf("plan s: %+v %v, %d commits", apps, err, f.appCommits("acme"))
	}
	if again, _ := f.h.InstallInitialApplications(context.Background(), rec, orgintake.InitialApplicationsOf); !reflect.DeepEqual(again.Present, initialNames) || f.appCommits("acme") != len(initialNames) {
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
// then reports done.
func TestPipeline_CommitsTheInitialApplicationsOfThePlan(t *testing.T) {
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
	if got := f.h.runOrganizationPipeline(context.Background(), rec); got.State != store.STSDone || f.appCommits("acme") != len(initialNames) {
		t.Fatalf("state %q, %d Application commits, want done and %d", got.State, f.appCommits("acme"), len(initialNames))
	}
}

// TestPipeline_TheApplicationsDoNotWaitForTheCertificate — NET-632: while the
// vCluster is up and the certificate of the Organization's hosts is not issued
// (Ready=False ProvisioningIncomplete) the initial Applications are committed
// and the record is not done; it is done once the boundary is Ready.
func TestPipeline_TheApplicationsDoNotWaitForTheCertificate(t *testing.T) {
	f := newIntakeFixture(t)
	orgStore, err := store.NewOrganizationProvisionStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f.h.SetOrganizationDeps(OrganizationDeps{Store: orgStore, GitOps: DefaultOrganizationGitOpsWriter{}, OTECHFQDN: "t01.omani.works"})
	f.h.SetSovereignDepsFactory(func() (*sovereignDeps, error) { return &sovereignDeps{dyn: f.dyn}, nil })
	setStatus := func(phase, ready, reason string) {
		t.Helper()
		orgs := f.dyn.Resource(organizationGVR())
		cr, err := orgs.Get(context.Background(), "acme", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		cr.Object["status"] = map[string]any{"vcluster": map[string]any{"phase": phase},
			"conditions": []any{map[string]any{"type": "Ready", "status": ready, "reason": reason}}}
		if _, err := orgs.Update(context.Background(), cr, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	rec := store.OrganizationProvisionRecord{OrganizationID: "t-acme", Subdomain: "acme", ParentDomain: "omani.homes", AdminEmail: "a@acme.test",
		DomainMode: store.OrganizationDomainFreeSubdomain, OTECHFQDN: "t01.omani.works", TenantNamespace: "acme",
		State: store.STSTenantRegistered, PlanSlug: "m"}
	if err := orgStore.Save(&rec); err != nil {
		t.Fatal(err)
	}
	setStatus("Pending", "False", "VClusterPending")
	if got := f.h.runOrganizationPipeline(context.Background(), rec); got.State != store.STSTenantRegistered || f.appCommits("acme") != 0 {
		t.Fatalf("vCluster pending: state %q, %d Application commits; want held and none", got.State, f.appCommits("acme"))
	}
	setStatus("Provisioning", "False", "ProvisioningIncomplete")
	if got := f.h.runOrganizationPipeline(context.Background(), rec); got.State != store.STSTenantRegistered || f.appCommits("acme") != len(initialNames) {
		t.Fatalf("no certificate: state %q, %d Application commits; want held and %d", got.State, f.appCommits("acme"), len(initialNames))
	}
	setStatus("Ready", "True", "Reconciled")
	if got := f.h.runOrganizationPipeline(context.Background(), rec); got.State != store.STSDone || f.appCommits("acme") != len(initialNames) {
		t.Fatalf("Ready: state %q, %d Application commits; want done and still %d", got.State, f.appCommits("acme"), len(initialNames))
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
