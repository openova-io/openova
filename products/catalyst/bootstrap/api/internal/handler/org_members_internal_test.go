// org_members_internal_test.go: the two routes the organizations service calls
// for a change of the console's Team page, with the paths and the body of the
// shared contract package orgmembers, down to the committed owner list
// (ACC-630).
package handler

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/services/shared/orgmembers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/orgintake"
)

const organizationsBearer = "Bearer organizations-token"

func (f *intakeFixture) member(t *testing.T, path, bearer string, change orgmembers.RecordChange) (int, map[string]any) {
	t.Helper()
	r := chi.NewRouter()
	r.Post(orgmembers.RecordSetPattern, f.rt.HandleSetMember)
	r.Post(orgmembers.RecordRemovePattern, f.rt.HandleRemoveMember)
	r.Post(orgmembers.RecordAcceptPattern, f.rt.HandleAcceptMember)
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(intakeJSON(t, change)))
	if bearer != "" {
		req.Header.Set("Authorization", bearer)
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	out := map[string]any{}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("the answer is not JSON: %q", rec.Body.String())
	}
	return rec.Code, out
}

// roleInRecord is the role the committed file of Organization slug gives the
// person, "" when the person is not on its list.
func (f *intakeFixture) roleInRecord(t *testing.T, slug, email string) string {
	t.Helper()
	owners, _, err := unstructured.NestedSlice(f.org.orgFile(t, slug).Object, "spec", "owners")
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range owners {
		if m := o.(map[string]interface{}); m["email"] == email {
			return m["role"].(string)
		}
	}
	return ""
}

func TestInternalOrgMembers_AnInvitationReachesTheRecordAndARemovalLeavesIt(t *testing.T) {
	f := newIntakeFixture(t)
	f.controllerRan(t, "zeta")
	if code, ans := f.call(t, provisioningBearer, intakeJSON(t, order("zeta", "order-1", "m")), false); code != http.StatusCreated {
		t.Fatalf("create: %d %v", code, ans)
	}
	installTokenReviewReactor(t, f.core, orgintake.OrganizationsServiceAccount, orgintake.Audience)
	const dev = "dev@example.test"
	set, remove := orgmembers.RecordSet("zeta"), orgmembers.RecordRemove("zeta")
	before := f.org.orgFile(t, "zeta").Object["spec"]
	for role, recorded := range map[string]string{orgmembers.RoleAdmin: "admin", orgmembers.RoleMember: "developer", orgmembers.RoleViewer: "viewer"} {
		change := orgmembers.RecordChange{TenantID: "tenant-zeta", Email: dev, Role: role}
		if code, ans := f.member(t, set, organizationsBearer, change); code != http.StatusOK && code != http.StatusAccepted {
			t.Fatalf("set %s: %d %v", role, code, ans)
		}
		if got := f.roleInRecord(t, "zeta", dev); got != recorded {
			t.Fatalf("role %s is recorded as %q, want %q", role, got, recorded)
		}
		n := f.orgCommits()
		if code, ans := f.member(t, set, organizationsBearer, change); code != http.StatusOK || ans["status"] != "present" || f.orgCommits() != n {
			t.Fatalf("set %s again: %d %v, %d commits more; want 200 present and none", role, code, ans, f.orgCommits()-n)
		}
	}
	if code, ans := f.member(t, remove, organizationsBearer, orgmembers.RecordChange{TenantID: "tenant-zeta", Email: dev}); code != http.StatusOK && code != http.StatusAccepted {
		t.Fatalf("remove: %d %v", code, ans)
	}
	if after := f.org.orgFile(t, "zeta").Object["spec"]; !reflect.DeepEqual(after, before) {
		t.Fatalf("the record after the removal:\n%v\nwant it as before the invitation:\n%v", after, before)
	}
	n := f.orgCommits()
	if code, ans := f.member(t, remove, organizationsBearer, orgmembers.RecordChange{TenantID: "tenant-zeta", Email: dev}); code != http.StatusOK || ans["status"] != "absent" || f.orgCommits() != n {
		t.Fatalf("remove again: %d %v; want 200 absent and no commit", code, ans)
	}

	owners, _, _ := unstructured.NestedSlice(f.org.orgFile(t, "zeta").Object, "spec", "owners")
	owner := owners[0].(map[string]interface{})["email"].(string)
	for name, c := range map[string]struct {
		path, bearer string
		change       orgmembers.RecordChange
		code         int
		err          string
	}{
		"no caller":       {set, "", orgmembers.RecordChange{TenantID: "tenant-zeta", Email: dev, Role: "viewer"}, http.StatusUnauthorized, ""},
		"owner":           {set, organizationsBearer, orgmembers.RecordChange{TenantID: "tenant-zeta", Email: owner, Role: "viewer"}, http.StatusConflict, "is-owner"},
		"remove an owner": {remove, organizationsBearer, orgmembers.RecordChange{TenantID: "tenant-zeta", Email: owner}, http.StatusConflict, "is-owner"},
		"role owner":      {set, organizationsBearer, orgmembers.RecordChange{TenantID: "tenant-zeta", Email: dev, Role: "owner"}, http.StatusUnprocessableEntity, "invalid-role"},
		"no address":      {set, organizationsBearer, orgmembers.RecordChange{TenantID: "tenant-zeta", Email: "nobody", Role: "viewer"}, http.StatusUnprocessableEntity, "invalid-email"},
		"unknown":         {orgmembers.RecordSet("nobody"), organizationsBearer, orgmembers.RecordChange{TenantID: "tenant-zeta", Email: dev, Role: "viewer"}, http.StatusNotFound, "no-organization"},
	} {
		code, ans := f.member(t, c.path, c.bearer, c.change)
		if code != c.code || (c.err != "" && ans["error"] != c.err) || f.orgCommits() != n {
			t.Errorf("%s: %d %v, %d commits more; want %d %s and none", name, code, ans, f.orgCommits()-n, c.code, c.err)
		}
	}

	for _, email := range []string{"jane.doe@example.test", "jane_doe@example.test", "o'brien@example.test"} {
		if code, ans := f.member(t, set, organizationsBearer, orgmembers.RecordChange{TenantID: "tenant-zeta", Email: email, Role: "viewer"}); code != http.StatusOK && code != http.StatusAccepted {
			t.Fatalf("set %s: %d %v", email, code, ans)
		}
		if got := f.roleInRecord(t, "zeta", email); got != "viewer" {
			t.Fatalf("%s is recorded as %q, want viewer", email, got)
		}
	}
}

// TestInternalOrgMembers_TheEnvironmentsOfADeveloper: the list that the Team
// page offers, and what the record takes of it over the same routes.
func TestInternalOrgMembers_TheEnvironmentsOfADeveloper(t *testing.T) {
	f := newIntakeFixture(t)
	f.controllerRan(t, "zeta")
	if code, ans := f.call(t, provisioningBearer, intakeJSON(t, order("zeta", "order-1", "m")), false); code != http.StatusCreated {
		t.Fatalf("create: %d %v", code, ans)
	}
	installTokenReviewReactor(t, f.core, orgintake.OrganizationsServiceAccount, orgintake.Audience)
	for name, org := range map[string]string{"zeta-prod": "zeta", "zeta-dev": "zeta", "beta-prod": "beta"} {
		f.org.Put(intent.OfferRepo, intent.EnvironmentPath(orgSimFQDN, name), []byte("apiVersion: "+intent.EnvironmentAPIVersion+
			"\nkind: Environment\nmetadata:\n  name: "+name+"\nspec:\n  organizationRef: "+org+"\n"))
	}
	r := chi.NewRouter()
	r.Get(orgmembers.RecordEnvironmentsPattern, f.rt.HandleListEnvironments)
	r.Get(orgmembers.RecordSetPattern, f.rt.HandleListMembers)
	read := func(path, bearer string, into any) int {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", bearer)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if err := json.Unmarshal(rec.Body.Bytes(), into); err != nil {
			t.Fatalf("%s: %q", path, rec.Body)
		}
		return rec.Code
	}
	var offered orgmembers.OrganizationEnvironments
	if code := read(orgmembers.RecordEnvironments("zeta", "tenant-zeta"), organizationsBearer, &offered); code != http.StatusOK || !reflect.DeepEqual(offered.Environments, []string{"zeta-dev", "zeta-prod"}) {
		t.Fatalf("the Environments: %d %v", code, offered)
	}
	if code := read(orgmembers.RecordEnvironments("zeta", "tenant-other"), organizationsBearer, &map[string]any{}); code != http.StatusConflict {
		t.Fatalf("with the id of another Organization: %d", code)
	}
	const dev = "dev@example.test"
	change := orgmembers.RecordChange{TenantID: "tenant-zeta", Email: dev, Role: orgmembers.RoleMember, Environments: &offered.Environments}
	if code, ans := f.member(t, orgmembers.RecordSet("zeta"), organizationsBearer, change); code != http.StatusOK && code != http.StatusAccepted {
		t.Fatalf("set: %d %v", code, ans)
	}
	var people orgmembers.RecordPeople
	read(orgmembers.RecordRead("zeta", "tenant-zeta"), organizationsBearer, &people)
	if p := people.People[len(people.People)-1]; p.Email != dev || !reflect.DeepEqual(p.Environments, offered.Environments) {
		t.Fatalf("the record answers %+v, want the Environments %v", people, offered.Environments)
	}
	n := f.orgCommits()
	for name, c := range map[string]struct {
		path  string
		role  string
		names []string
		code  string
	}{
		"one of nobody":  {orgmembers.RecordSet("zeta"), orgmembers.RoleMember, []string{"beta-prod"}, "invalid-environment"},
		"an admin's":     {orgmembers.RecordSet("zeta"), orgmembers.RoleAdmin, offered.Environments, "invalid-environment"},
		"with a removal": {orgmembers.RecordRemove("zeta"), "", offered.Environments, "invalid-role"},
	} {
		code, ans := f.member(t, c.path, organizationsBearer, orgmembers.RecordChange{TenantID: "tenant-zeta", Email: dev, Role: c.role, Environments: &c.names})
		if code != http.StatusUnprocessableEntity || ans["error"] != c.code || f.orgCommits() != n {
			t.Errorf("%s: %d %v; want 422 %s and no commit", name, code, ans, c.code)
		}
	}
}

// TestInternalOrgMembers_TheNextRequestHasTheRoleOfNow: a session that stays
// open gives its person, at the next request, what the record of that
// Organization gives now. The person's place in another Organization, and the
// session of a sovereign-admin with the same address, stay as they were.
func TestInternalOrgMembers_TheNextRequestHasTheRoleOfNow(t *testing.T) {
	f := newIntakeFixture(t)
	for _, slug := range []string{"zeta", "beta"} {
		f.controllerRan(t, slug)
		if code, ans := f.call(t, provisioningBearer, intakeJSON(t, order(slug, "order-"+slug, "m")), false); code != http.StatusCreated {
			t.Fatalf("create %s: %d %v", slug, code, ans)
		}
	}
	installTokenReviewReactor(t, f.core, orgintake.OrganizationsServiceAccount, orgintake.Audience)
	f.h.SetSovereignDepsFactory(func() (*sovereignDeps, error) { return &sovereignDeps{dyn: f.dyn}, nil })
	const person = "dev@example.test"
	change := func(slug, role string) {
		t.Helper()
		path := orgmembers.RecordSet(slug)
		if role == "" {
			path = orgmembers.RecordRemove(slug)
		}
		if code, ans := f.member(t, path, organizationsBearer, orgmembers.RecordChange{TenantID: "tenant-" + slug, Email: person, Role: role}); code != http.StatusOK && code != http.StatusAccepted {
			t.Fatalf("%s in %s: %d %v", role, slug, code, ans)
		}
	}
	// The same claims throughout: nobody signs in again.
	in := map[string]*auth.Claims{}
	for _, slug := range []string{"zeta", "beta"} {
		in[slug] = &auth.Claims{Email: person, Tier: orgScopedTier, Org: slug}
	}
	admin := &auth.Claims{Email: person, Tier: "admin", RealmAccess: auth.RealmAccess{Roles: []string{"catalyst-admin"}}}
	want := func(when, method string, claims *auth.Claims, status int, code string) {
		t.Helper()
		w := guarded(f.h, orgScopeGuardTestHandler, method, "/api/v1/org/applications", sovereignHost, claims)
		if w.Code != status || !strings.Contains(w.Body.String(), code) {
			t.Errorf("%s, %s in %q: %d %s; want %d %s", when, method, claims.Org, w.Code, w.Body.String(), status, code)
		}
	}
	elsewhere := func(when string) {
		t.Helper()
		want(when, http.MethodPost, in["beta"], http.StatusOK, "ok")
		want(when, http.MethodPost, admin, http.StatusOK, "ok")
	}

	change("beta", orgmembers.RoleAdmin)
	change("zeta", orgmembers.RoleAdmin)
	want("as Admin", http.MethodPost, in["zeta"], http.StatusOK, "ok")
	change("zeta", orgmembers.RoleViewer)
	want("as Viewer", http.MethodPost, in["zeta"], http.StatusForbidden, "org-admin-required")
	want("as Viewer", http.MethodGet, in["zeta"], http.StatusOK, "ok")
	elsewhere("after another role in zeta")
	change("zeta", "")
	want("removed", http.MethodGet, in["zeta"], http.StatusForbidden, "org-membership-required")
	want("removed", http.MethodPost, in["zeta"], http.StatusForbidden, "org-membership-required")
	elsewhere("after the removal from zeta")
	change("zeta", orgmembers.RoleViewer)
	want("invited again", http.MethodGet, in["zeta"], http.StatusOK, "ok")
	elsewhere("after the second invitation to zeta")
}

// TestInternalOrgMembers_OnlyTheOrganizationsServiceMayCall — a team is
// changed by the service that judged the person who asks, and by no other: not
// by the provisioning service, not by a caller CallersEnv admits to the other
// routes. And the organizations service creates no Organization.
func TestInternalOrgMembers_OnlyTheOrganizationsServiceMayCall(t *testing.T) {
	const named = "system:serviceaccount:org-services:named"
	f := newIntakeFixture(t)
	f.env[orgintake.CallersEnv] = named
	f.controllerRan(t, "zeta")
	if code, ans := f.call(t, provisioningBearer, intakeJSON(t, order("zeta", "order-1", "m")), false); code != http.StatusCreated {
		t.Fatalf("create: %d %v", code, ans)
	}
	n := f.orgCommits()
	const dev = "dev@example.test"
	for _, user := range []string{orgintake.ProvisioningServiceAccount, named, "system:serviceaccount:default:organizations"} {
		installTokenReviewReactor(t, f.core, user, orgintake.Audience)
		for path, change := range map[string]orgmembers.RecordChange{
			orgmembers.RecordSet("zeta"):    {TenantID: "tenant-zeta", Email: dev, Role: orgmembers.RoleViewer},
			orgmembers.RecordRemove("zeta"): {TenantID: "tenant-zeta", Email: dev},
		} {
			if code, ans := f.member(t, path, organizationsBearer, change); code != http.StatusForbidden || ans["error"] != "unauthorized-sa" {
				t.Errorf("%s on %s: %d %v; want 403 unauthorized-sa", user, path, code, ans)
			}
		}
	}
	installTokenReviewReactor(t, f.core, orgintake.OrganizationsServiceAccount, orgintake.Audience)
	if code, ans := f.call(t, organizationsBearer, intakeJSON(t, order("eta", "order-2", "m")), false); code != http.StatusForbidden || ans["error"] != "unauthorized-sa" {
		t.Errorf("the organizations service creates an Organization: %d %v; want 403 unauthorized-sa", code, ans)
	}
	if got := f.orgCommits(); got != n {
		t.Errorf("%d commits by callers who are refused", got-n)
	}
}
